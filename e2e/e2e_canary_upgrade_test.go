package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stackrox/rox/operator/api/v1alpha1"
	v1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/stackrox/acs-fleet-manager/e2e/testutil"
	"github.com/stackrox/acs-fleet-manager/internal/central/constants"
	"github.com/stackrox/acs-fleet-manager/internal/central/pkg/api/public"
	"github.com/stackrox/acs-fleet-manager/internal/central/pkg/gitops"
	"github.com/stackrox/acs-fleet-manager/internal/central/pkg/services"
	"github.com/stackrox/acs-fleet-manager/pkg/client/fleetmanager"
	fmImpl "github.com/stackrox/acs-fleet-manager/pkg/client/fleetmanager/impl"
)

const (
	namespace              = "rhacs"
	gitopsConfigmapName    = "gitops-config"
	gitopsConfigmapDataKey = "config.yaml"
	canaryRelease          = "rhacs-operator-canary"
)

var _ = Describe("Fleetshard-sync Targeted Upgrade", Ordered, func() {
	var (
		client *fleetmanager.Client
		ctx    = context.Background()
	)

	BeforeEach(func() {
		testutil.SkipIf(!runCanaryUpgradeTests, "Skipping canary upgrade test")
		option := fmImpl.OptionFromEnv()
		auth, err := fmImpl.NewStaticAuth(ctx, fmImpl.StaticOption{StaticToken: option.Static.StaticToken})
		Expect(err).ToNot(HaveOccurred())
		client, err = fmImpl.NewClient(fleetManagerEndpoint, auth)
		Expect(err).ToNot(HaveOccurred())
	})

	if fmEndpointEnv := os.Getenv("FLEET_MANAGER_ENDPOINT"); fmEndpointEnv != "" {
		fleetManagerEndpoint = fmEndpointEnv
	}

	Describe("should upgrade the central", Ordered, func() {
		ctx := ctx
		var createdCentral *public.CentralRequest
		var centralNamespace string

		AfterAll(func() {
			testutil.SkipIf(!runCanaryUpgradeTests, "Skipping canary upgrade test")
			cleanupCanaryOperator(ctx)
		})

		It("creates central", func() {
			centralName := newCentralName()
			request := public.CentralRequestPayload{
				CloudProvider: dpCloudProvider,
				MultiAz:       true,
				Name:          centralName,
				Region:        dpRegion,
			}
			resp, _, err := client.PublicAPI().CreateCentral(ctx, true, request)
			Expect(err).To(Not(HaveOccurred()))
			createdCentral = &resp
			Expect(err).To(Not(HaveOccurred()))
			Expect(constants.CentralRequestStatusAccepted.String()).To(Equal(createdCentral.Status))
			centralNamespace, err = services.FormatNamespace(createdCentral.Id)
			debugGitopsConfig(ctx)
			Eventually(assertCentralLabelSelectorPresent(ctx, centralNamespace, "dev")).
				WithTimeout(waitTimeout).
				WithPolling(defaultPolling).
				Should(Succeed())
		})

		It("installs canary operator", func() {
			chartVersion := os.Getenv("ACS_OPERATOR_CHART_VERSION")
			if chartVersion == "" {
				output, err := exec.CommandContext(ctx, "bash", "-ec",
					"source ../dev/env/defaults/00-defaults.env\nprintf '%s' \"$ACS_OPERATOR_CHART_VERSION_DEFAULT\"",
				).Output()
				Expect(err).NotTo(HaveOccurred())
				chartVersion = string(output)
			}
			Expect(chartVersion).NotTo(BeEmpty())
			Expect(runHelm(ctx, "install", canaryRelease, "rhacs-operator",
				"--repo", getEnvDefault("ACS_OPERATOR_CHART_REPO", "https://mirror.openshift.com/pub/rhacs/charts/"),
				"--version", chartVersion,
				"--namespace", namespace,
				"--set", "crd.enabled=false",
				"--set-json", "manager.args=[]",
				"--set-string", "manager.envOverrides.CENTRAL_LABEL_SELECTOR=rhacs.redhat.com/version-selector=canary",
				"--set-string", "manager.envOverrides.SECURED_CLUSTER_LABEL_SELECTOR=rhacs.redhat.com/version-selector=canary",
				"--set-string", "manager.envOverrides.SECURED_CLUSTER_RECONCILER_ENABLED=true",
				"--wait", "--timeout", waitTimeout.String(),
			)).To(Succeed())
		})

		It("upgrade central", func() {
			DeferCleanup(removeCentralGitopsOverride, ctx, createdCentral.Id)
			Expect(updateGitopsConfig(ctx, func(config gitops.Config) gitops.Config {
				config.TenantResources.Overrides = append(config.TenantResources.Overrides,
					overrideCentralWithPatch(createdCentral.Id, reconciledByOperatorPatch("canary")),
				)
				return config
			})).To(Succeed())
			debugGitopsConfig(ctx)
			Eventually(assertCentralLabelSelectorPresent(ctx, centralNamespace, "canary")).
				WithTimeout(waitTimeout).
				WithPolling(defaultPolling).
				Should(Succeed())

			// A label change alone does not prove that an operator selects canary.
			// Remove an operator-managed resource and require a fresh reconciliation.
			var service v1.Service
			serviceKey := ctrlClient.ObjectKey{Namespace: centralNamespace, Name: "central"} // pragma: allowlist secret
			Eventually(func() error {
				return k8sClient.Get(ctx, serviceKey, &service)
			}).WithTimeout(waitTimeout).WithPolling(defaultPolling).Should(Succeed())
			serviceUID := service.UID
			Expect(k8sClient.Delete(ctx, &service, ctrlClient.Preconditions{UID: &serviceUID})).To(Succeed())
			Eventually(func(g Gomega) {
				var recreated v1.Service
				g.Expect(k8sClient.Get(ctx, serviceKey, &recreated)).To(Succeed())
				g.Expect(recreated.UID).NotTo(Equal(serviceUID))
				g.Expect(recreated.DeletionTimestamp).To(BeNil())
			}).WithTimeout(waitTimeout).WithPolling(defaultPolling).
				Should(Succeed(), "an operator selecting canary must reconcile Central and recreate its Service")
		})

		It("delete central", func() {
			Expect(deleteCentralByID(ctx, client, createdCentral.Id)).
				To(Succeed())
			Eventually(testutil.AssertCentralRequestDeprovisioning(ctx, client, createdCentral.Id)).
				WithTimeout(waitTimeout).
				WithPolling(defaultPolling).
				Should(Succeed())
		})
	})
})

func runHelm(ctx context.Context, args ...string) error {
	commandCtx, cancel := context.WithTimeout(ctx, waitTimeout+time.Minute)
	defer cancel()
	output, err := exec.CommandContext(commandCtx, "helm", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("helm %v: %w\n%s", args, err, output)
	}
	return nil
}

func cleanupCanaryOperator(ctx context.Context) {
	// Keep canary running until no Central in the cluster requires it.
	Eventually(func() error {
		var centrals v1alpha1.CentralList
		if err := k8sClient.List(ctx, &centrals, ctrlClient.MatchingLabels{
			"rhacs.redhat.com/version-selector": "canary",
		}); err != nil {
			return err
		}
		if len(centrals.Items) != 0 {
			return fmt.Errorf("%d Central(s) still require the canary operator", len(centrals.Items))
		}
		return nil
	}).WithTimeout(waitTimeout).WithPolling(defaultPolling).
		Should(Succeed(), "leaving canary installed until no Centrals have the canary label")
	Expect(runHelm(ctx, "uninstall", canaryRelease, "--namespace", namespace,
		"--ignore-not-found", "--wait", "--timeout", waitTimeout.String(),
	)).To(Succeed())
}

func assertCentralLabelSelectorPresent(ctx context.Context, centralNamespace, version string) func() error {
	return func() error {
		var centralCR v1alpha1.Central
		if err := assertCentralCRExists(ctx, &centralCR, centralNamespace)(); err != nil {
			return fmt.Errorf("failed finding central CR in namespace %s: %w", centralNamespace, err)
		}
		if centralCR.Labels == nil {
			return fmt.Errorf("central CR in namespace %s has no labels", centralNamespace)
		}
		if centralCR.GetLabels()["rhacs.redhat.com/version-selector"] != version {
			return fmt.Errorf("central CR in namespace %s has incorrect label selector %s", centralNamespace, centralCR.GetLabels()["rhacs.redhat.com/version-selector"])
		}
		return nil
	}
}

func debugGitopsConfig(ctx context.Context) {
	var configMap v1.ConfigMap
	if err := k8sClient.Get(ctx, ctrlClient.ObjectKey{Namespace: namespace, Name: gitopsConfigmapName}, &configMap); err != nil {
		if k8sErrors.IsNotFound(err) {
			GinkgoLogr.Info("configmap not found")
			return
		}
		GinkgoLogr.Error(err, "error getting configmap")
		return
	}
	var config gitops.Config
	if err := yaml.Unmarshal([]byte(configMap.Data[gitopsConfigmapDataKey]), &config); err != nil {
		GinkgoLogr.Error(err, "error unmarshalling configmap data")
		return
	}
	GinkgoLogr.Info("configmap data", "config", config)
}

func updateGitopsConfig(ctx context.Context, updateFn func(config gitops.Config) gitops.Config) error {
	exists := true
	var configMap v1.ConfigMap
	var config gitops.Config
	if err := k8sClient.Get(ctx, ctrlClient.ObjectKey{Namespace: namespace, Name: gitopsConfigmapName}, &configMap); err != nil {
		if !k8sErrors.IsNotFound(err) {
			return err
		}
		exists = false
		configMap = v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      gitopsConfigmapName,
			},
			Data: map[string]string{},
		}
	} else {
		if err := yaml.Unmarshal([]byte(configMap.Data[gitopsConfigmapDataKey]), &config); err != nil {
			return err
		}
	}

	updated := updateFn(config)
	updatedYaml, err := yaml.Marshal(updated)
	if err != nil {
		return err
	}
	configMap.Data[gitopsConfigmapDataKey] = string(updatedYaml)
	if !exists {
		return k8sClient.Create(ctx, &configMap)
	}
	return k8sClient.Update(ctx, &configMap)
}

func overrideCentralWithPatch(centralID, patch string) gitops.TenantResourceOverride {
	return gitops.TenantResourceOverride{
		InstanceIDs: []string{centralID},
		Values:      patch,
	}
}

func removeCentralGitopsOverride(ctx context.Context, centralID string) error {
	return updateGitopsConfig(ctx, func(config gitops.Config) gitops.Config {
		config.TenantResources.Overrides = slices.DeleteFunc(config.TenantResources.Overrides, func(override gitops.TenantResourceOverride) bool {
			return slices.Contains(override.InstanceIDs, centralID) &&
				len(override.InstanceIDs) == 1 && len(override.ClusterIDs) == 0
		})
		for i := range config.TenantResources.Overrides {
			override := &config.TenantResources.Overrides[i]
			override.InstanceIDs = slices.DeleteFunc(override.InstanceIDs, func(id string) bool {
				return id == centralID
			})
		}
		return config
	})
}

func reconciledByOperatorPatch(rolloutGroup string) string {
	return `rolloutGroup: ` + rolloutGroup
}
