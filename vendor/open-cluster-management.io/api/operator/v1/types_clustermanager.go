// Copyright Contributors to the Open Cluster Management project
package v1

import (
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +genclient:nonNamespaced
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster

// ClusterManager configures the controllers on the hub that govern registration and work distribution for attached Klusterlets.
// In Default mode, ClusterManager will only be deployed in open-cluster-management-hub namespace.
// In Hosted mode, ClusterManager will be deployed in the namespace with the same name as cluster manager.
type ClusterManager struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Spec represents a desired deployment configuration of controllers that govern registration and work distribution for attached Klusterlets.
	// +kubebuilder:default={deployOption: {mode: Default}}
	Spec ClusterManagerSpec `json:"spec"`

	// Status represents the current status of controllers that govern the lifecycle of managed clusters.
	// +optional
	Status ClusterManagerStatus `json:"status,omitempty"`
}

// ClusterManagerSpec represents a desired deployment configuration of controllers that govern registration and work distribution for attached Klusterlets.
// The spiffe registration driver needs the Default mode: in Hosted mode the gRPC server would run on a
// management cluster, with a stored kubeconfig for the hub.
// +kubebuilder:validation:XValidation:rule="!has(self.registrationConfiguration) || !has(self.registrationConfiguration.registrationDrivers) || !self.registrationConfiguration.registrationDrivers.exists(d, d.authType == 'spiffe') || !has(self.deployOption) || !has(self.deployOption.mode) || self.deployOption.mode == 'Default'",message="the spiffe registration driver needs deployOption.mode Default"
type ClusterManagerSpec struct {
	// registrationImagePullSpec represents the desired image of registration controller/webhook installed on hub.
	// +optional
	// +kubebuilder:default=quay.io/open-cluster-management/registration
	RegistrationImagePullSpec string `json:"registrationImagePullSpec,omitempty"`

	// workImagePullSpec represents the desired image configuration of work controller/webhook installed on hub.
	// +optional
	// +kubebuilder:default=quay.io/open-cluster-management/work
	WorkImagePullSpec string `json:"workImagePullSpec,omitempty"`

	// placementImagePullSpec represents the desired image configuration of placement controller/webhook installed on hub.
	// +optional
	// +kubebuilder:default=quay.io/open-cluster-management/placement
	PlacementImagePullSpec string `json:"placementImagePullSpec,omitempty"`

	// addOnManagerImagePullSpec represents the desired image configuration of addon manager controller/webhook installed on hub.
	// +optional
	// +kubebuilder:default=quay.io/open-cluster-management/addon-manager
	AddOnManagerImagePullSpec string `json:"addOnManagerImagePullSpec,omitempty"`

	// nodePlacement enables explicit control over the scheduling of the deployed pods.
	// +optional
	NodePlacement NodePlacement `json:"nodePlacement,omitempty"`

	// deployOption contains the options of deploying a cluster-manager
	// Default mode is used if DeployOption is not set.
	// +optional
	// +kubebuilder:default={mode: Default}
	DeployOption ClusterManagerDeployOption `json:"deployOption,omitempty"`

	// registrationConfiguration contains the configuration of registration
	// +optional
	RegistrationConfiguration *RegistrationHubConfiguration `json:"registrationConfiguration,omitempty"`

	// workConfiguration contains the configuration of work
	// +optional
	// +kubebuilder:default={workDriver: kube}
	WorkConfiguration *WorkConfiguration `json:"workConfiguration,omitempty"`

	// addOnManagerConfiguration contains the configuration of addon manager
	// +optional
	AddOnManagerConfiguration *AddOnManagerConfiguration `json:"addOnManagerConfiguration,omitempty"`

	// placementConfiguration contains the configuration of placement
	// +optional
	PlacementConfiguration *PlacementConfiguration `json:"placementConfiguration,omitempty"`

	// serverConfiguration contains the configuration for http/grpc server.
	// +optional
	ServerConfiguration *ServerConfiguration `json:"serverConfiguration,omitempty"`

	// ResourceRequirement specify QoS classes of deployments managed by clustermanager.
	// It applies to all the containers in the deployments.
	// +optional
	ResourceRequirement *ResourceRequirement `json:"resourceRequirement,omitempty"`
}

// NodePlacement describes node scheduling configuration for the pods.
type NodePlacement struct {
	// NodeSelector defines which Nodes the Pods are scheduled on. The default is an empty list.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations are attached by pods to tolerate any taint that matches
	// the triple <key,value,effect> using the matching operator <operator>.
	// The default is an empty list.
	// +optional
	Tolerations []v1.Toleration `json:"tolerations,omitempty"`
}

type RegistrationHubConfiguration struct {
	// AutoApproveUser represents a list of users that can auto approve CSR and accept client. If the credential of the
	// bootstrap-hub-kubeconfig matches to the users, the cluster created by the bootstrap-hub-kubeconfig will
	// be auto-registered into the hub cluster. This takes effect only when ManagedClusterAutoApproval feature gate
	// is enabled.
	// +optional
	AutoApproveUsers []string `json:"autoApproveUsers,omitempty"`

	// FeatureGates represents the list of feature gates for registration
	// If it is set empty, default feature gates will be used.
	// If it is set, featuregate/Foo is an example of one item in FeatureGates:
	//   1. If featuregate/Foo does not exist, registration-operator will discard it
	//   2. If featuregate/Foo exists and is false by default. It is now possible to set featuregate/Foo=[false|true]
	//   3. If featuregate/Foo exists and is true by default. If a cluster-admin upgrading from 1 to 2 wants to continue having featuregate/Foo=false,
	//  	he can set featuregate/Foo=false before upgrading. Let's say the cluster-admin wants featuregate/Foo=false.
	// +optional
	FeatureGates []FeatureGate `json:"featureGates,omitempty"`

	// RegistrationDrivers represent the list of hub registration drivers that contain information used by hub to initialize the hub cluster
	// A RegistrationDriverHub contains details of authentication type and the hub cluster ARN
	// +optional
	// +listType=map
	// +listMapKey=authType
	RegistrationDrivers []RegistrationDriverHub `json:"registrationDrivers,omitempty"`

	// ImporterConfiguration represents the configuration of the cluster importer
	// +optional
	ImporterConfiguration *ImporterConfiguration `json:"importerConfiguration,omitempty"`
}

type ImporterConfiguration struct {
	// renderers specifies which import renderers to use.
	// Valid values are: "render-auto", "render-from-config-secret"
	// +optional
	Renderers []string `json:"renderers,omitempty"`
}

const (
	// AwsIrsaAuthType represents the authentication type that uses AWS IRSA
	AwsIrsaAuthType = "awsirsa"
	// CSRAuthType represents the authentication type that uses Kubernetes CSR
	CSRAuthType = "csr"
	// GRPCAuthType represents the authentication type that uses gRPC.
	GRPCAuthType = "grpc"
	// SPIFFEAuthType represents the authentication type that uses SPIRE-issued SPIFFE
	// X.509-SVIDs over gRPC. OCM issues no certificate or token in this mode.
	SPIFFEAuthType = "spiffe"
)

const (
	// DefaultSPIFFEAgentIDTemplate is the default layout of Klusterlet agent SPIFFE IDs, from
	// enhancement #199.
	DefaultSPIFFEAgentIDTemplate = "spiffe://{trustDomain}/ocm/cluster/{cluster}/agent/{role}"
	// DefaultSPIFFEAddOnAgentIDTemplate is the default layout of add-on agent SPIFFE IDs, from
	// enhancement #199.
	DefaultSPIFFEAddOnAgentIDTemplate = "spiffe://{trustDomain}/ocm/cluster/{cluster}/addon/{addon}/agent/{agent}"
)

const (
	// GRPCSPIFFEProtocol is the endpoint exposure protocol of the separate gRPC listener used
	// by the spiffe registration driver.
	GRPCSPIFFEProtocol = "grpc-spiffe"
)

// AwsCredentialSource selects how the awsirsa registration driver obtains AWS credentials.
// +kubebuilder:validation:Enum=IRSA;PodIdentity
type AwsCredentialSource string

const (
	// AwsCredentialSourceIRSA annotates the service accounts with eks.amazonaws.com/role-arn.
	AwsCredentialSourceIRSA AwsCredentialSource = "IRSA"
	// AwsCredentialSourcePodIdentity leaves the service accounts unannotated so an EKS Pod
	// Identity association is used instead.
	AwsCredentialSourcePodIdentity AwsCredentialSource = "PodIdentity"
)

// GRPCAuthSigner is the signer name used when creating CSRs for gRPC authentication.
const GRPCAuthSigner = "open-cluster-management.io/grpc"

const (
	// CSRUsernameAnnotation is added to a CSR to identify the user who requested the CSR.
	// This should only be honored when registration driver is grpc and the csr user name
	// is service account of grpc server.
	CSRUsernameAnnotation = "open-cluster-management.io/csr-user"
)

// +kubebuilder:validation:XValidation:rule="self.authType != 'spiffe' || has(self.spiffe)",message="spiffe is required when authType is spiffe"
type RegistrationDriverHub struct {

	// authType is the type of the authentication used by hub to initialize the Hub cluster.
	// Possible values are csr, awsirsa, grpc and spiffe.
	// +required
	// +kubebuilder:default:=csr
	// +kubebuilder:validation:Enum=csr;awsirsa;grpc;spiffe
	AuthType string `json:"authType,omitempty"`

	// csr represents the configuration for csr driver.
	// +optional
	CSR *CSRConfig `json:"csr,omitempty"`

	// awsirsa represents the configuration for awsirsa driver.
	// +optional
	AwsIrsa *AwsIrsaConfig `json:"awsirsa,omitempty"`

	// grpc represents the configuration for gRPC driver.
	// +optional
	GRPC *GRPCRegistrationConfig `json:"grpc,omitempty"`

	// spiffe represents the configuration for the spiffe driver. It is required when
	// authType is spiffe. Effective only when the SPIFFERegistration feature gate is enabled.
	// +optional
	SPIFFE *SPIFFERegistrationConfig `json:"spiffe,omitempty"`
}

// SPIFFERegistrationConfig configures the spiffe registration driver on the hub. Agents
// authenticate with SPIRE-issued X.509-SVIDs; nothing here is secret.
type SPIFFERegistrationConfig struct {
	// trustDomain is the hub's own SPIFFE trust domain, for example ocm-hub.example.org. The
	// hub gRPC server's SVID is in it. Agents may be in other trust domains; see
	// agentTrustDomains.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[a-z0-9._-]+$`
	TrustDomain string `json:"trustDomain"`

	// agentTrustDomains are the trust domains the hub accepts Klusterlet and add-on agents
	// from. An agent whose SVID comes from any other trust domain is refused. Each managed
	// cluster is pinned to one of them with the open-cluster-management.io/spiffe-trust-domain
	// annotation. The hub's SPIRE must federate with every trust domain listed here other than
	// its own. The hub's own trustDomain is always accepted, whether or not it is listed here;
	// if this is empty, only trustDomain is accepted. GetAgentTrustDomains returns the full set.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=255
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9._-]+$`
	AgentTrustDomains []string `json:"agentTrustDomains,omitempty"`

	// agentIDTemplate is the layout of Klusterlet agent SPIFFE IDs. The hub reads the cluster
	// name and the agent role from an agent's SPIFFE ID with it. It must start with
	// spiffe://{trustDomain}/, where {trustDomain} stands for any of the accepted agent trust
	// domains. Path placeholders: {cluster} and {role} (required; role is registration, work or
	// klusterlet) and {namespace} (optional; the namespace the agent runs in, never used for
	// authorization). Each placeholder fills a whole path segment and appears at most once, and
	// at least one segment is fixed text. The Klusterlets must use the same template. The
	// cluster-manager operator checks these rules and otherwise sets Applied to False with reason
	// InvalidSPIFFEConfiguration.
	// +optional
	// +kubebuilder:default:="spiffe://{trustDomain}/ocm/cluster/{cluster}/agent/{role}"
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^spiffe://\{trustDomain\}(/(([A-Za-z0-9._-]*[A-Za-z0-9_-][A-Za-z0-9._-]*|[.]{3,})|\{[A-Za-z]+\}))+$`
	AgentIDTemplate string `json:"agentIDTemplate,omitempty"`

	// addOnAgentIDTemplate is the layout of add-on agent SPIFFE IDs. Path placeholders:
	// {cluster}, {addon} and {agent} (required) and {namespace} (optional; the add-on's install
	// namespace, never used for authorization). The rules of agentIDTemplate apply, and no
	// SPIFFE ID may match both templates. The Klusterlets must use the same template.
	// +optional
	// +kubebuilder:default:="spiffe://{trustDomain}/ocm/cluster/{cluster}/addon/{addon}/agent/{agent}"
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^spiffe://\{trustDomain\}(/(([A-Za-z0-9._-]*[A-Za-z0-9_-][A-Za-z0-9._-]*|[.]{3,})|\{[A-Za-z]+\}))+$`
	AddOnAgentIDTemplate string `json:"addOnAgentIDTemplate,omitempty"`

	// serverSPIFFEID is the SPIFFE ID the hub gRPC server presents to agents. It must be in
	// trustDomain; the cluster-manager operator otherwise sets Applied to False with reason
	// InvalidSPIFFEConfiguration.
	// If it is not set, spiffe://<trustDomain>/ocm/hub/grpc-server is used.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^spiffe://[a-z0-9._-]+(/([A-Za-z0-9._-]*[A-Za-z0-9_-][A-Za-z0-9._-]*|[.]{3,}))+$`
	ServerSPIFFEID string `json:"serverSPIFFEID,omitempty"`

	// workloadAPISocket is the address of the local SPIRE agent's Workload API, as mounted
	// into the gRPC server pod by the SPIFFE CSI driver.
	// +optional
	// +kubebuilder:default:="unix:///spiffe-workload-api/spire-agent.sock"
	WorkloadAPISocket string `json:"workloadAPISocket,omitempty"`

	// maxSVIDLifetime must be at least the longest SVID TTL SPIRE issues to OCM agents, in any
	// of agentTrustDomains. When a ManagedCluster is deleted, the hub keeps it terminating for
	// this long plus maxClockSkew, so no SVID issued before the deletion can recreate it.
	// +optional
	// +kubebuilder:default:="24h"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=24
	// +kubebuilder:validation:Pattern="^([0-9]{1,5}(s|m|h))+$"
	// +kubebuilder:validation:XValidation:rule="duration(self) <= duration('99999h')",message="must be at most 99999h"
	MaxSVIDLifetime *metav1.Duration `json:"maxSVIDLifetime,omitempty"`

	// maxClockSkew is the allowed clock difference between the hub and the SPIRE servers of
	// every trust domain. It is used by the SVID validity check and added to the delete
	// guard's wait.
	// +optional
	// +kubebuilder:default:="5m"
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=24
	// +kubebuilder:validation:Pattern="^([0-9]{1,5}(s|m|h))+$"
	// +kubebuilder:validation:XValidation:rule="duration(self) <= duration('99999h')",message="must be at most 99999h"
	MaxClockSkew *metav1.Duration `json:"maxClockSkew,omitempty"`

	// autoApprovedIdentities are the SPIFFE IDs whose clusters are accepted automatically, as
	// autoApprovedIdentities of the csr and grpc drivers are for their users. It applies only
	// with the ManagedClusterAutoApproval feature gate, and only to a cluster's first join: the
	// cluster is accepted if the SPIFFE ID of the agent that created it matches an entry. An
	// entry is a SPIFFE ID in which "*" matches one whole path segment, for example
	// spiffe://ocm-hub.example.org/ocm/cluster/*/agent/registration. With no entry, clusters
	// of the spiffe driver are never accepted automatically.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=512
	// +kubebuilder:validation:items:Pattern=`^spiffe://[a-z0-9._-]+(/(([A-Za-z0-9._-]*[A-Za-z0-9_-][A-Za-z0-9._-]*|[.]{3,})|\*))+$`
	AutoApprovedIdentities []string `json:"autoApprovedIdentities,omitempty"`
}

type ServerConfiguration struct {
	// imagePullSpec is the image for the server
	ImagePullSpec string `json:"imagePullSpec,omitempty"`

	// featureGates represents the features enabled for the server
	FeatureGates []FeatureGate `json:"featureGates,omitempty"`

	// endpointsExposure represents the configuration for endpoints exposure of the server.
	// +optional
	EndpointsExposure []EndpointExposure `json:"endpointsExposure,omitempty"`
}

type EndpointExposure struct {
	// usage defines the usage of the endpoint. It could be "agentToHub" indicating the endpoint is used
	// for communication between agent and hub, or "consumer" indicating the endpoint is used for external consumer.
	// +optional
	Usage string `json:"usage,omitempty"`

	// protocol is the protocol used for the endpoint, could be https, grpc or grpc-spiffe.
	// grpc-spiffe is the separate gRPC listener of the spiffe registration driver; its
	// exposure is configured in the grpc field.
	// +kubebuilder:default:=grpc
	// +kubebuilder:validation:Enum=grpc;https;grpc-spiffe
	// +required
	Protocol string `json:"protocol"`

	// grpc represents the configuration for grpc endpoint. It is also used for the
	// grpc-spiffe endpoint.
	GRPC *Endpoint `json:"grpc,omitempty"`

	// https represents the configuration for https endpoint.
	HTTPS *Endpoint `json:"https,omitempty"`
}

type Endpoint struct {
	// type specifies how the endpoint is exposed.
	// You may need to apply an object to expose the endpoint, for example: a route.
	// +kubebuilder:default:=hostname
	// +kubebuilder:validation:Enum=hostname;loadBalancer;route
	// +required
	Type EndpointExposureType `json:"type,omitempty"`

	// hostname points to a fixed hostname for serving agents' handshakes.
	// +optional
	Hostname *HostnameConfig `json:"hostname,omitempty"`

	// LoadBalancer points customized configuration for loadBalancer type.
	// +optional
	LoadBalancer *LoadBalancerConfig `json:"loadBalancer,omitempty"`

	// Route points customized configuration for route type.
	// +optional
	Route *RouteConfig `json:"route,omitempty"`
}

// HostnameConfig references a fixed hostname.
type HostnameConfig struct {
	// host is the host name of the endpoint.
	// +required
	Host string `json:"host"`

	// caBundle of the endpoint.
	// +optional
	CABundle []byte `json:"caBundle,omitempty"`
}

// LoadBalancerConfig references customized configuration for LoadBalancer type.
type LoadBalancerConfig struct {
	// Host is the customized host name of the endpoint.
	// +optional
	Host string `json:"host,omitempty"`

	// CABundle is a customized caBundle of the endpoint.
	// +optional
	CABundle []byte `json:"caBundle,omitempty"`

	// Service customizes the LoadBalancer Service generated by the operator.
	// +optional
	Service *LoadBalancerServiceConfig `json:"service,omitempty"`
}

// LoadBalancerServiceConfig customizes the generated LoadBalancer Service.
type LoadBalancerServiceConfig struct {
	// Metadata customizes the metadata of the generated Service.
	// +optional
	Metadata *LoadBalancerServiceMetadata `json:"metadata,omitempty"`
}

// LoadBalancerServiceMetadata defines the metadata applied to the generated LoadBalancer Service.
type LoadBalancerServiceMetadata struct {
	// Annotations are added to the generated Service. For example, on AWS,
	// "service.beta.kubernetes.io/aws-load-balancer-scheme: internal" creates an internal load balancer.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// Labels are added to the generated Service.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// RouteConfig references customized configuration for Route type.
type RouteConfig struct {
	// Host is the customized host name of the endpoint.
	// +optional
	Host string `json:"host,omitempty"`

	// CABundle is a customized caBundle of the endpoint.
	// +optional
	CABundle []byte `json:"caBundle,omitempty"`
}

// EndpointExposureType represents the type of endpoint exposure.
type EndpointExposureType string

const (
	// EndpointTypeHostname is the endpoint exposure type for hostname.
	EndpointTypeHostname EndpointExposureType = "hostname"

	// EndpointTypeLoadBalancer is the endpoint exposure type for load balancer.
	EndpointTypeLoadBalancer EndpointExposureType = "loadBalancer"

	// EndpointTypeRoute is the endpoint exposure type for route.
	EndpointTypeRoute EndpointExposureType = "route"
)

type CSRConfig struct {
	// AutoApprovedIdentities represent a list of approved users
	// +optional
	AutoApprovedIdentities []string `json:"autoApprovedIdentities,omitempty"`
}

type AwsIrsaConfig struct {
	// This represents the hub cluster ARN
	// Example - arn:aws:eks:us-west-2:123456789010:cluster/hub-cluster1
	// Non-commercial partitions are supported too, e.g. arn:aws-us-gov:eks:us-gov-west-1:123456789010:cluster/hub-cluster1
	// +optional
	// +kubebuilder:validation:Pattern=`^arn:aws(?:-[a-z0-9]+)*:eks:([a-zA-Z0-9-]+):(\d{12}):cluster/([a-zA-Z0-9-]+)$`
	HubClusterArn string `json:"hubClusterArn,omitempty"`

	// AutoApprovedIdentities represent a list of approved arn patterns
	// +optional
	AutoApprovedIdentities []string `json:"autoApprovedIdentities,omitempty"`

	// List of tags to be added to AWS resources created by hub while processing awsirsa registration request
	// Example - "product:v1:tenant:app-name=My-App"
	// +optional
	Tags []string `json:"tags,omitempty"`

	// resourceManagement controls whether the hub creates and deletes the per-cluster
	// ocm-hub-<suffix> IAM roles and their EKS access entries. With UseExisting both must be
	// provisioned ahead of time, the hub only verifies that the access entry exists, and Tags is ignored.
	// +optional
	// +kubebuilder:default=Managed
	ResourceManagement AwsResourceManagement `json:"resourceManagement,omitempty"`

	// credentialSource selects how AWS credentials are obtained. IRSA annotates the service
	// accounts with eks.amazonaws.com/role-arn; PodIdentity leaves them unannotated so an
	// EKS Pod Identity association is used instead.
	// +optional
	// +kubebuilder:default:=IRSA
	CredentialSource AwsCredentialSource `json:"credentialSource,omitempty"`
}

// AwsResourceManagement controls whether the hub manages the per-cluster AWS resources for
// the awsirsa driver.
// +kubebuilder:validation:Enum=Managed;UseExisting
type AwsResourceManagement string

const (
	// AwsResourceManagementManaged has the hub create and delete the IAM roles and EKS access entries.
	AwsResourceManagementManaged AwsResourceManagement = "Managed"
	// AwsResourceManagementUseExisting expects both to be pre-provisioned; the hub only verifies
	// that the access entry exists.
	AwsResourceManagementUseExisting AwsResourceManagement = "UseExisting"
)

// GRPC represents the configuration for gRPC registration driver.
type GRPCRegistrationConfig struct {
	// AutoApprovedIdentities represent a list of approved users
	// +optional
	AutoApprovedIdentities []string `json:"autoApprovedIdentities,omitempty"`
}

type WorkConfiguration struct {
	// FeatureGates represents the list of feature gates for work
	// If it is set empty, default feature gates will be used.
	// If it is set, featuregate/Foo is an example of one item in FeatureGates:
	//   1. If featuregate/Foo does not exist, registration-operator will discard it
	//   2. If featuregate/Foo exists and is false by default. It is now possible to set featuregate/Foo=[false|true]
	//   3. If featuregate/Foo exists and is true by default. If a cluster-admin upgrading from 1 to 2 wants to continue having featuregate/Foo=false,
	//  	he can set featuregate/Foo=false before upgrading. Let's say the cluster-admin wants featuregate/Foo=false.
	// +optional
	FeatureGates []FeatureGate `json:"featureGates,omitempty"`

	// WorkDriver represents the type of work driver. Possible values are "kube", "mqtt", or "grpc".
	// If not provided, the default value is "kube".
	// If set to non-"kube" drivers, the klusterlet need to use the same driver.
	// and the driver configuration must be provided in a secret named "work-driver-config"
	// in the namespace where the cluster manager is running, adhering to the following structure:
	// config.yaml: |
	//   <driver-config-in-yaml>
	//
	// For detailed driver configuration, please refer to the sdk-go documentation: https://github.com/open-cluster-management-io/sdk-go/blob/main/pkg/cloudevents/README.md#supported-protocols-and-drivers
	//
	// +optional
	// +kubebuilder:default:=kube
	// +kubebuilder:validation:Enum=kube;mqtt;grpc
	WorkDriver WorkDriverType `json:"workDriver,omitempty"`
}

// WorkDriverType represents the type of work driver.
type WorkDriverType string

const (
	// WorkDriverTypeKube is the work driver type for kube.
	WorkDriverTypeKube WorkDriverType = "kube"
	// WorkDriverTypeMqtt is the work driver type for mqtt.
	WorkDriverTypeMqtt WorkDriverType = "mqtt"
	// WorkDriverTypeGrpc is the work driver type for grpc.
	WorkDriverTypeGrpc WorkDriverType = "grpc"
)

type AddOnManagerConfiguration struct {
	// FeatureGates represents the list of feature gates for addon manager
	// If it is set empty, default feature gates will be used.
	// If it is set, featuregate/Foo is an example of one item in FeatureGates:
	//   1. If featuregate/Foo does not exist, registration-operator will discard it
	//   2. If featuregate/Foo exists and is false by default. It is now possible to set featuregate/Foo=[false|true]
	//   3. If featuregate/Foo exists and is true by default. If a cluster-admin upgrading from 1 to 2 wants to continue having featuregate/Foo=false,
	//  	he can set featuregate/Foo=false before upgrading. Let's say the cluster-admin wants featuregate/Foo=false.
	// +optional
	FeatureGates []FeatureGate `json:"featureGates,omitempty"`
}

type PlacementConfiguration struct {
	// FeatureGates represents the list of feature gates for placement
	// If it is set empty, default feature gates will be used.
	// If it is set, featuregate/Foo is an example of one item in FeatureGates:
	//   1. If featuregate/Foo does not exist, registration-operator will discard it
	//   2. If featuregate/Foo exists and is false by default. It is now possible to set featuregate/Foo=[false|true]
	//   3. If featuregate/Foo exists and is true by default. If a cluster-admin upgrading from 1 to 2 wants to continue having featuregate/Foo=false,
	//  	he can set featuregate/Foo=false before upgrading. Let's say the cluster-admin wants featuregate/Foo=false.
	// +optional
	FeatureGates []FeatureGate `json:"featureGates,omitempty"`
}

type FeatureGate struct {
	// Feature is the key of feature gate. e.g. featuregate/Foo.
	// +kubebuilder:validation:Required
	// +required
	Feature string `json:"feature"`

	// Mode is either Enable, Disable, "" where "" is Disable by default.
	// In Enable mode, a valid feature gate `featuregate/Foo` will be set to "--featuregate/Foo=true".
	// In Disable mode, a valid feature gate `featuregate/Foo` will be set to "--featuregate/Foo=false".
	// +kubebuilder:default:=Disable
	// +kubebuilder:validation:Enum:=Enable;Disable
	// +optional
	Mode FeatureGateModeType `json:"mode,omitempty"`
}

type FeatureGateModeType string

const (
	// FeatureGateModeTypeEnable is the feature gate type to enable a feature.
	FeatureGateModeTypeEnable FeatureGateModeType = "Enable"
	// FeatureGateModeTypeDisable is the feature gate type to disable a feature.
	FeatureGateModeTypeDisable FeatureGateModeType = "Disable"
)

// DefaultClusterManagerConfiguration represents customized configurations for clustermanager in the Default mode.
type DefaultClusterManagerConfiguration struct {
	// RegistrationWebhookConfiguration represents the customized webhook-server configuration of registration.
	// +optional
	RegistrationWebhookConfiguration DefaultWebhookConfiguration `json:"registrationWebhookConfiguration,omitempty"`

	// WorkWebhookConfiguration represents the customized webhook-server configuration of work.
	// +optional
	WorkWebhookConfiguration DefaultWebhookConfiguration `json:"workWebhookConfiguration,omitempty"`

	// AddonWebhookConfiguration represents the customized webhook-server configuration of addons.
	// +optional
	AddonWebhookConfiguration DefaultWebhookConfiguration `json:"addonWebhookConfiguration,omitempty"`
}

// HostedClusterManagerConfiguration represents customized configurations we need to set for clustermanager in the Hosted mode.
type HostedClusterManagerConfiguration struct {
	// RegistrationWebhookConfiguration represents the customized webhook-server configuration of registration.
	// +optional
	RegistrationWebhookConfiguration HostedWebhookConfiguration `json:"registrationWebhookConfiguration,omitempty"`

	// WorkWebhookConfiguration represents the customized webhook-server configuration of work.
	// +optional
	WorkWebhookConfiguration HostedWebhookConfiguration `json:"workWebhookConfiguration,omitempty"`
}

// BindConfiguration represents customization of server bindings
type BindConfiguration struct {
	// Port represents the primary bind port of a server. The default value is 9443.
	// +optional
	// +kubebuilder:default=9443
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// HealthProbePort represents the bind port of a webhook-server's healthcheck endpoint. The default value is 8000.
	// Healthchecks may be disabled by setting a value less than or equal to 0.
	// +optional
	// +kubebuilder:default=8000
	// +kubebuilder:validation:Maximum=65535
	HealthProbePort int32 `json:"healthProbePort"`

	// MetricsPort represents the bind port for a webhook-server's metric endpoint. The default value is 8080.
	// Metrics may be disabled by setting a value less than or equal to 0.
	// +optional
	// +kubebuilder:default=8080
	// +kubebuilder:validation:Maximum=65535
	MetricsPort int32 `json:"metricsPort"`

	// HostNetwork enables running webhook pods in host networking mode.
	// This may be required in some installations, such as EKS with Calico CNI,
	// to allow the API Server to communicate with the webhook pods.
	// +optional
	HostNetwork bool `json:"hostNetwork,omitempty"`
}

// DefaultWebhookConfiguration represents customization of webhook servers running in default installation mode
type DefaultWebhookConfiguration struct {
	// BindConfiguration represents server bind configuration for the webhook server
	BindConfiguration *BindConfiguration `json:"bindConfiguration,omitempty"`
}

// HostedWebhookConfiguration represents customization of webhook servers running in hosted installation mode
type HostedWebhookConfiguration struct {
	// Address represents the address of a webhook-server.
	// It could be in IP format or fqdn format.
	// The Address must be reachable by apiserver of the hub cluster.
	// +required
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=^(([a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9\-]*[a-zA-Z0-9])\.)*([A-Za-z0-9]|[A-Za-z0-9][A-Za-z0-9\-]*[A-Za-z0-9])$
	Address string `json:"address"`

	// Port represents the external port of a webhook-server. The default value of Port is 443.
	// +optional
	// +kubebuilder:default=443
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// BindConfiguration represents server bind configuration for the webhook server
	BindConfiguration *BindConfiguration `json:"bindConfiguration,omitempty"`
}

// ClusterManagerDeployOption describes the deployment options for cluster-manager
type ClusterManagerDeployOption struct {
	// Mode can be Default or Hosted.
	// In Default mode, the Hub is installed as a whole and all parts of Hub are deployed in the same cluster.
	// In Hosted mode, only crd and configurations are installed on one cluster(defined as hub-cluster). Controllers run in another
	// cluster (defined as management-cluster) and connect to the hub with the kubeconfig in secret of "external-hub-kubeconfig"(a kubeconfig
	// of hub-cluster with cluster-admin permission).
	// Note: Do not modify the Mode field once it's applied.
	// +required
	// +kubebuilder:validation:Required
	// +kubebuilder:default=Default
	// +kubebuilder:validation:Enum=Default;Hosted
	Mode InstallMode `json:"mode,omitempty"`

	// Default includes optional configurations for clustermanager in the Default mode.
	// +optional
	Default *DefaultClusterManagerConfiguration `json:"default,omitempty"`

	// Hosted includes configurations we need for clustermanager in the Hosted mode.
	// +optional
	Hosted *HostedClusterManagerConfiguration `json:"hosted,omitempty"`
}

// InstallMode represents the mode of deploy cluster-manager or klusterlet
type InstallMode string

const (
	// InstallModeDefault is the default deploy mode.
	// The cluster-manager will be deployed in the hub-cluster, the klusterlet will be deployed in the managed-cluster.
	InstallModeDefault InstallMode = "Default"

	// InstallModeHosted means deploying components outside.
	// The cluster-manager will be deployed outside the hub-cluster, the klusterlet will be deployed outside the managed-cluster.
	InstallModeHosted InstallMode = "Hosted"

	// InstallModeSingleton means deploying components as a single controller.
	InstallModeSingleton InstallMode = "Singleton"

	// InstallModeSingleton means deploying components as a single controller in hosted mode.
	InstallModeSingletonHosted InstallMode = "SingletonHosted"
)

// ClusterManagerStatus represents the current status of the registration and work distribution controllers running on the hub.
type ClusterManagerStatus struct {
	// ObservedGeneration is the last generation change you've dealt with
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions contain the different condition statuses for this ClusterManager.
	// Valid condition types are:
	// Applied: Components in hub are applied.
	// Available: Components in hub are available and ready to serve.
	// Progressing: Components in hub are in a transitioning state.
	// Degraded: Components in hub do not match the desired configuration and only provide
	// degraded service.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions"`

	// Generations are used to determine when an item needs to be reconciled or has changed in a way that needs a reaction.
	// +optional
	Generations []GenerationStatus `json:"generations,omitempty"`

	// RelatedResources are used to track the resources that are related to this ClusterManager.
	// +optional
	RelatedResources []RelatedResourceMeta `json:"relatedResources,omitempty"`
}

// RelatedResourceMeta represents the resource that is managed by an operator
type RelatedResourceMeta struct {
	// group is the group of the resource that you're tracking
	// +required
	Group string `json:"group"`

	// version is the version of the thing you're tracking
	// +required
	Version string `json:"version"`

	// resource is the resource type of the resource that you're tracking
	// +required
	Resource string `json:"resource"`

	// namespace is where the thing you're tracking is
	// +optional
	Namespace string `json:"namespace"`

	// name is the name of the resource that you're tracking
	// +required
	Name string `json:"name"`
}

// GenerationStatus keeps track of the generation for a given resource so that decisions about forced updates can be made.
// The definition matches the GenerationStatus defined in github.com/openshift/api/v1
type GenerationStatus struct {
	// group is the group of the resource that you're tracking
	// +required
	Group string `json:"group"`

	// version is the version of the resource that you're tracking
	// +required
	Version string `json:"version"`

	// resource is the resource type of the resource that you're tracking
	// +required
	Resource string `json:"resource"`

	// namespace is where the resource that you're tracking is
	// +optional
	Namespace string `json:"namespace"`

	// name is the name of the resource that you're tracking
	// +required
	Name string `json:"name"`

	// lastGeneration is the last generation of the resource that controller applies
	// +required
	LastGeneration int64 `json:"lastGeneration" protobuf:"varint,5,opt,name=lastGeneration"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// ClusterManagerList is a collection of deployment configurations for registration and work distribution controllers.
type ClusterManagerList struct {
	metav1.TypeMeta `json:",inline"`
	// Standard list metadata.
	// More info: https://git.k8s.io/community/contributors/devel/api-conventions.md#types-kinds
	// +optional
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items is a list of deployment configurations for registration and work distribution controllers.
	Items []ClusterManager `json:"items"`
}

const (
	// The types of ClusterManager condition status.
	// ConditionClusterManagerApplied is the ClusterManager condition status which means all components have been applied on the hub.
	ConditionClusterManagerApplied = "Applied"
	// ConditionHubRegistrationDegraded is the ClusterManager condition status which means the registration is not ready to serve on the hub.
	ConditionHubRegistrationDegraded = "HubRegistrationDegraded"
	// ConditionHubPlacementDegraded is the ClusterManager condition status which means the placement is not ready to serve on the hub.
	ConditionHubPlacementDegraded = "HubPlacementDegraded"
	// ConditionProgressing is the ClusterManager condition status which means the ClusterManager are in upgrading phase.
	ConditionProgressing = "Progressing"
	// ConditionMigrationSucceeded is the ClusterManager condition status which means the API migration is succeeded on the hub.
	ConditionMigrationSucceeded = "MigrationSucceeded"

	// ReasonClusterManagerApplied is the reason of the ConditionClusterManagerApplied condition to show all resources are applied.
	ReasonClusterManagerApplied = "ClusterManagerApplied"
	// ReasonRuntimeResourceApplyFailed is the reason of the ConditionClusterManagerApplied condition to show it is failed to apply deployments.
	ReasonRuntimeResourceApplyFailed = "RuntimeResourceApplyFailed"
	// ReasonServiceAccountSyncFailed is the reason of the ConditionClusterManagerApplied condition to show it is failed to apply serviceAccounts.
	ReasonServiceAccountSyncFailed = "ServiceAccountSyncFailed"
	// ReasonClusterManagerCRDApplyFailed is the reason of the ConditionClusterManagerApplied condition to show it is failed to apply CRDs.
	ReasonClusterManagerCRDApplyFailed = "CRDApplyFailed"
	// ReasonWebhookApplyFailed is the reason of the ConditionClusterManagerApplied condition to show it is failed to apply webhooks.
	ReasonWebhookApplyFailed = "WebhookApplyFailed"

	// ReasonDeploymentRolling is the reason of the ConditionProgressing condition to show the deployed deployments are rolling.
	ReasonDeploymentRolling = "ClusterManagerDeploymentRolling"
	// ReasonUpToDate is the reason of the ConditionProgressing condition to show the deployed deployments are up-to-date.
	ReasonUpToDate = "ClusterManagerUpToDate"

	// ReasonStorageVersionMigrationFailed is the reason of the ConditionMigrationSucceeded condition to show the API storageVersion migration is failed.
	ReasonStorageVersionMigrationFailed = "StorageVersionMigrationFailed"
	// ReasonStorageVersionMigrationProcessing is the reason of the ConditionMigrationSucceeded condition to show the API storageVersion migration is not completed.
	ReasonStorageVersionMigrationProcessing = "StorageVersionMigrationProcessing"
	// ReasonStorageVersionMigrationSucceed is the reason of the ConditionMigrationSucceeded condition to show the API storageVersion migration is succeeded.
	ReasonStorageVersionMigrationSucceed = "StorageVersionMigrationSucceed"

	// ReasonGetRegistrationDeploymentFailed is the reason of the ConditionRegistrationDegraded condition to show getting registration deployment failed.
	ReasonGetRegistrationDeploymentFailed = "GetRegistrationDeploymentFailed"
	// ReasonUnavailableRegistrationPod is the reason of the ConditionRegistrationDegraded condition to show the registration pods are unavailable.
	ReasonUnavailableRegistrationPod = "UnavailableRegistrationPod"
	// ReasonRegistrationFunctional is the reason of the ConditionRegistrationDegraded condition to show registration is functional.
	ReasonRegistrationFunctional = "RegistrationFunctional"

	// ReasonGetPlacementDeploymentFailed is the reason of the ConditionPlacementDegraded condition to show it is failed get placement deployment.
	ReasonGetPlacementDeploymentFailed = "GetPlacementDeploymentFailed"
	// ReasonUnavailablePlacementPod is the reason of the ConditionPlacementDegraded condition to show  the registration pods are unavailable.
	ReasonUnavailablePlacementPod = "UnavailablePlacementPod"
	// ReasonPlacementFunctional is the reason of the ConditionPlacementDegraded condition to show placement is functional.
	ReasonPlacementFunctional = "PlacementFunctional"
)
