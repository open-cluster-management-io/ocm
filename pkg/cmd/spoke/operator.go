package spoke

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/utils/clock"

	ocmfeature "open-cluster-management.io/api/feature"

	commonoptions "open-cluster-management.io/ocm/pkg/common/options"
	"open-cluster-management.io/ocm/pkg/features"
	"open-cluster-management.io/ocm/pkg/operator/operators/klusterlet"
	"open-cluster-management.io/ocm/pkg/operator/operators/klusterlet/controllers/ssarcontroller"
	registration "open-cluster-management.io/ocm/pkg/registration/spoke"
	singletonspoke "open-cluster-management.io/ocm/pkg/singleton/spoke"
	"open-cluster-management.io/ocm/pkg/version"
	work "open-cluster-management.io/ocm/pkg/work/spoke"
)

const agentCmdName = "agent"

// NewKlusterletOperatorCmd generate a command to start klusterlet operator
func NewKlusterletOperatorCmd() *cobra.Command {
	opts := commonoptions.NewOptions()
	klOptions := klusterlet.Options{}
	cmdConfig := opts.
		NewControllerCommandConfig("klusterlet", version.Get(), klOptions.RunKlusterletOperator, clock.RealClock{})
	cmd := cmdConfig.NewCommandWithContext(context.TODO())
	cmd.Use = "klusterlet"
	cmd.Short = "Start the klusterlet operator"

	// add disable leader election flag
	flags := cmd.Flags()
	flags.BoolVar(&klOptions.SkipPlaceholderHubSecret, "skip-placeholder-hub-secret", false,
		"If set, will skip ensuring a placeholder hub secret which is originally intended for pulling "+
			"work image before approved")
	if err := flags.MarkDeprecated("skip-placeholder-hub-secret", "flag is not used in the operator."); err != nil {
		utilruntime.Must(err)
	}
	flags.StringVar(&klOptions.ControlPlaneNodeLabelSelector, "control-plane-node-label-selector",
		"node-role.kubernetes.io/master=", "control plane node labels, "+
			"e.g. 'environment=production', 'tier notin (frontend,backend)'")
	flags.Int32Var(&klOptions.DeploymentReplicas, "deployment-replicas", 0,
		"Number of deployment replicas, operator will automatically determine replicas if not set")
	flags.BoolVar(&klOptions.DisableAddonNamespace, "disable-default-addon-namespace", false,
		"If set, will not create default open-cluster-management-agent-addon ns")

	flags.BoolVar(&klOptions.EnableSyncLabels, "enable-sync-labels", false,
		"If set, will sync the labels of Klusterlet CR to all agent resources")
	flags.DurationVar(&klOptions.HubKubeConfigCheckInterval, "hub-kubeconfig-check-interval", ssarcontroller.DefaultHubKubeConfigCheckInterval,
		"Interval between successful hub kubeconfig permission checks. Klusterlet and kubeconfig Secret changes trigger immediate checks.")
	cmd.PreRunE = func(_ *cobra.Command, _ []string) error {
		if klOptions.HubKubeConfigCheckInterval <= 0 {
			return fmt.Errorf("--hub-kubeconfig-check-interval must be positive")
		}
		return nil
	}

	opts.AddFlags(flags)
	// The klusterlet operator does not receive --tls-min-version /
	// --tls-cipher-suites flags from its deployment manifest (unlike the spoke
	// agent deployments it manages). Instead, the ocm-tls-profile ConfigMap is
	// written by the tls-profile-sync sidecar running in the same pod.
	// ApplyTLSFromConfigMapToCommand installs a PersistentPreRunE hook that
	// reads that ConfigMap once before library-go's StartController starts the
	// health/metrics server (port 8443), so the server uses the cluster TLS
	// profile from the first request.
	// When the ConfigMap changes the tls-profile-sync sidecar causes the pod
	// to restart, and this hook re-reads the updated ConfigMap on the next startup.
	opts.ApplyTLSFromConfigMapToCommand(cmd)

	return cmd
}

// NewKlusterletAgentCmd is to start the singleton agent including registration/work
func NewKlusterletAgentCmd() *cobra.Command {
	ctx, cancel := context.WithCancel(context.TODO())
	commonOptions := commonoptions.NewAgentOptions()
	workOptions := work.NewWorkloadAgentOptions()
	registrationOption := registration.NewSpokeAgentOptions()

	agentConfig := singletonspoke.NewAgentConfig(commonOptions, registrationOption, workOptions, cancel)
	cmdConfig := commonOptions.CommonOpts.
		NewControllerCommandConfig("klusterlet-agent", version.Get(), agentConfig.RunSpokeAgent, clock.RealClock{}).
		WithHealthChecks(agentConfig.HealthCheckers()...)
	cmd := cmdConfig.NewCommandWithContext(ctx)
	cmd.Use = agentCmdName
	cmd.Short = "Start the klusterlet agent"

	flags := cmd.Flags()

	commonOptions.AddFlags(flags)
	workOptions.AddFlags(flags)
	registrationOption.AddFlags(flags)

	utilruntime.Must(features.SpokeMutableFeatureGate.Add(ocmfeature.DefaultSpokeRegistrationFeatureGates))
	utilruntime.Must(features.SpokeMutableFeatureGate.Add(ocmfeature.DefaultSpokeWorkFeatureGates))
	features.SpokeMutableFeatureGate.AddFlag(flags)
	// The klusterlet operator injects --tls-min-version and --tls-cipher-suites
	// into this agent's deployment manifest from the ocm-tls-profile ConfigMap.
	// ApplyTLSToCommand wires those CLI flags to the library-go health/metrics
	// server (port 8443) via a PersistentPreRunE hook so the server enforces
	// the cluster TLS profile.
	commonOptions.CommonOpts.ApplyTLSToCommand(cmd)
	return cmd
}
