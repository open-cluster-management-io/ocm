package manifests

import (
	operatorapiv1 "open-cluster-management.io/api/operator/v1"
)

type HubConfig struct {
	ClusterManagerName             string
	ClusterManagerNamespace        string
	OperatorNamespace              string
	RegistrationImage              string
	RegistrationAPIServiceCABundle string
	WorkImage                      string
	WorkAPIServiceCABundle         string
	PlacementImage                 string
	PlacementDebugServerEnabled    bool
	PlacementServingCertSecret     string
	SIGPlacementDecisionEnabled    bool
	PlacementFeatureGates          []string
	AddonAPIServiceCABundle        string
	Replica                        int32
	HostedMode                     bool
	RegistrationWebhook            Webhook
	WorkWebhook                    Webhook
	AddonWebhook                   Webhook
	RegistrationFeatureGates       []string
	WorkFeatureGates               []string
	AddOnManagerImage              string
	AddOnManagerEnabled            bool
	WorkControllerEnabled          bool
	ClusterProfileEnabled          bool
	AgentImage                     string
	CloudEventsDriverEnabled       bool
	ClusterImporterEnabled         bool
	ImporterRenderers              string
	WorkDriver                     string
	AutoApproveUsers               string
	ImagePullSecret                string
	ImagePullSecretName            string
	// ResourceRequirementResourceType is the resource requirement resource type for the cluster manager managed containers.
	ResourceRequirementResourceType operatorapiv1.ResourceQosClass
	// ResourceRequirements is the resource requirements for the cluster manager managed containers.
	// The type has to be []byte to use "indent" template function.
	ResourceRequirements              []byte
	ManagedClusterIdentityCreatorRole string
	AwsCredentialSource               string
	HubClusterArn                     string
	EnabledRegistrationDrivers        string
	AutoApprovedCSRUsers              string
	AutoApprovedARNPatterns           string
	AwsResourceTags                   string
	AwsResourceManagement             string
	Labels                            map[string]string
	LabelsString                      string
	GRPCAuthEnabled                   bool
	GRPCServerImage                   string
	GRPCAutoApprovedUsers             string
	GRPCEndpointType                  string
	// GRPCServerEnabled renders the gRPC server: grpc or spiffe is a registration driver.
	GRPCServerEnabled bool
	// SPIFFEAuthEnabled renders the SPIFFE listener of the gRPC server: spiffe is a registration
	// driver, the SPIFFERegistration feature gate is on, and its settings are valid.
	SPIFFEAuthEnabled          bool
	SPIFFETrustDomain          string
	SPIFFEAgentTrustDomains    string
	SPIFFEServerID             string
	SPIFFEWorkloadAPISocket    string
	SPIFFEAgentIDTemplate      string
	SPIFFEAddOnAgentIDTemplate string
	SPIFFEMaxSVIDLifetime      string
	SPIFFEMaxClockSkew         string
	// SPIFFEAutoApprovedIdentities is a comma-separated list of SPIFFE ID patterns.
	SPIFFEAutoApprovedIdentities string
	SPIFFEEndpointType           string
	// TLS configuration injected into all managed hub component deployments
	TLSMinVersion   string
	TLSCipherSuites string
	TLSGroups       string

	NetworkPoliciesEnabled bool
}

type Webhook struct {
	// Hosted configuration
	HostedIsIPFormat bool
	HostedAddress    string
	HostedPort       int32

	// Bind configuration
	Port            int32
	HealthProbePort int32
	MetricsPort     int32
	HostNetwork     bool
}
