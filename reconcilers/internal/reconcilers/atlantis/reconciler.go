package atlantis

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"text/template"

	artifactregistry "cloud.google.com/go/artifactregistry/apiv1"
	container "cloud.google.com/go/container/apiv1"

	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	"cloud.google.com/go/storage"
	"github.com/sirupsen/logrus"
	"github.com/statisticsnorway/dapla-ctrl/api/pkg/apiclient"
	"github.com/statisticsnorway/dapla-ctrl/api/pkg/apiclient/protoapi"
	"github.com/statisticsnorway/dapla-ctrl/reconcilers/internal/google"
	"github.com/statisticsnorway/dapla-ctrl/reconcilers/internal/google/serviceaccounts"
	admindirectory "google.golang.org/api/admin/directory/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/kubernetes"

	servingv1 "knative.dev/serving/pkg/client/clientset/versioned/typed/serving/v1"
)

const (
	reconcilerName = "atlantis"

	webhookSecretKey = "gh-webhook-secret" // #nosec G101 -- This is a config key, not a credential
	reposYamlKey     = "repos.yaml"

	wiAnnotationKey = "iam.gke.io/gcp-service-account"

	atlantisNamespaceConfigKey    = "namespace"
	atlantisProjectConfigKey      = "atlantis_project"
	atlantisBaseDomainConfigKey   = "atlantis_base_domain"
	atlantisImageConfigKey        = "atlantis_image"
	atlantisExtraEnvVarsConfigKey = "atlantis_extra_env_vars"

	memberGroupsConfigKey  = "member_groups"
	managerGroupsConfigKey = "manager_groups"

	clusterResourceNameConfigKey = "cluster_resource_name"
	tfStateProjectsConfigKey     = "tfstate_projects"
	githubAppIdConfigKey         = "github_app_id"

	logKubeDiffsConfigKey = "log_kubernetes_diffs"

	artifactRegistryPrefixKey = "artifact_registry_prefix"
)

type groupRole string

const (
	member  groupRole = "MEMBER"
	manager groupRole = "MANAGER"
)

var defaultDiskSize resource.Quantity = resource.MustParse("5Gi")

//go:embed repos.yaml
var defaultRepoConfig string

//go:embed defaultservice.yaml.gotmpl
var defaultKnativeServiceTemplate string

type reconciler struct {
	storageClient    *storage.Client
	serviceAccounts  *serviceaccounts.Client
	members          *admindirectory.MembersService
	folders          *resourcemanager.FoldersClient
	clusterManager   *container.ClusterManagerClient
	artifactRegistry *artifactregistry.Client

	knServices servingv1.ServingV1Interface
	k8sClient  kubernetes.Interface

	knativeServiceTemplate *template.Template

	config reconcilerConfig
}

type reconcilerConfig struct {
	TfstateProjects map[string]string

	ClusterResourceName string

	MemberGroups  []string
	ManagerGroups []string

	AtlantisProject      string
	AtlantisImage        string
	AtlantisNamespace    string
	AtlantisBaseDomain   string
	AtlantisExtraEnvVars map[string]string

	GithubAppId string

	LogDiffs bool

	ArtifactRegistryPrefix string
}

type optFunc func(*reconciler)

func New(ctx context.Context, googleServices *google.Services, opts ...optFunc) (*reconciler, error) {
	r := new(reconciler)

	if googleServices != nil {
		r.storageClient = googleServices.Storage
		r.serviceAccounts = googleServices.ServiceAccounts
		r.folders = googleServices.Folders
		r.members = googleServices.AdminDirectory.Members
		r.clusterManager = googleServices.ClusterManager
		r.artifactRegistry = googleServices.ArtifactRegistry
	}

	for _, opt := range opts {
		opt(r)
	}

	if r.storageClient == nil || r.serviceAccounts == nil ||
		r.members == nil || r.folders == nil ||
		r.clusterManager == nil || r.artifactRegistry == nil {
		return nil, errors.New("one or more google clients are nil, all need to be supplied")
	}

	if r.knativeServiceTemplate == nil {
		tmpl, err := template.New("").Parse(defaultKnativeServiceTemplate)
		if err != nil {
			return nil, err
		}
		r.knativeServiceTemplate = tmpl
	}

	return r, nil
}

func (r *reconciler) Configuration() *protoapi.NewReconciler {
	return &protoapi.NewReconciler{
		Name:        r.Name(),
		DisplayName: "Atlantis",
		Description: "Create and manage team Atlantis instances",
		MemberAware: true,
		Config: []*protoapi.ReconcilerConfigSpec{
			{
				Key:         atlantisNamespaceConfigKey,
				DisplayName: "Namespace",
				Description: "The namespace where the atlantis resources should be deployed",
			},
			{
				Key:         atlantisProjectConfigKey,
				DisplayName: "Atlantis Project ID",
				Description: "The GCP project of the atlantis cluster",
			},
			{
				Key:         atlantisBaseDomainConfigKey,
				DisplayName: "Atlantis base domain",
				Description: "Base domain for atlantis ingresses, appended to 'https://atlantis-name.'",
			},
			{
				Key:         atlantisImageConfigKey,
				DisplayName: "Atlantis OCI image",
				Description: "Image and tag to use for atlantis instances by default",
			},
			{
				Key:         atlantisExtraEnvVarsConfigKey,
				DisplayName: "Atlantis Extra Environment Variables",
				Description: "Environment variables to supply to the Atlantis container, format KEY=value,KEY2=value2",
			},
			{
				Key:         memberGroupsConfigKey,
				DisplayName: "Atlantis Member groups",
				Description: "Google groups of which every atlantis should be a member",
			},
			{
				Key:         managerGroupsConfigKey,
				DisplayName: "Atlantis Manager groups",
				Description: "Google groups of which every atlantis should be a manager",
			},
			{
				Key:         tfStateProjectsConfigKey,
				DisplayName: "Terraform State Projects",
				Description: "Map of environment names to their respective Terraform state projects",
			},
			{
				Key:         githubAppIdConfigKey,
				DisplayName: "GitHub App Id",
				Description: "The GitHub App Id the Atlantis should use",
			},
			{
				Key:         logKubeDiffsConfigKey,
				DisplayName: "Whether to log Kubernetes diffs",
				Description: "Logs potential diffs found in Kubernetes resources as INFO. Set to `true` to enable",
			},
			{
				Key:         clusterResourceNameConfigKey,
				DisplayName: "Resource name of the Atlantis cluster",
				Description: "The full `projects/*/locations/*/clusters/*` resource name of the Atlantis cluster",
			},
			{
				Key:         artifactRegistryPrefixKey,
				DisplayName: "Resource name prefix of Artifact Registry repos",
				Description: "The full resource name prefix of AR repos. E.g. `projects/.../locations/.../repositories/`",
			},
		},
	}
}

func (r *reconciler) Name() string {
	return reconcilerName
}

func (r *reconciler) Reconcile(ctx context.Context, client *apiclient.APIClient, daplaTeam *protoapi.Team, log logrus.FieldLogger) error {
	if err := r.updateConfig(ctx, client); err != nil {
		return fmt.Errorf("update config: %w", err)
	}

	configResponse, err := client.Atlantis().GetTeamAtlantis(ctx, &protoapi.GetTeamAtlantisRequest{TeamSlug: daplaTeam.Slug})
	if err != nil && status.Code(err) == codes.NotFound {
		log.Debug("skipping team as they have no atlantis config")
		return nil
	} else if err != nil {
		return fmt.Errorf("get team atlantis config: %w", err)
	}
	config := configResponse.Config

	// All team atlantis instances should have their resources prefixed with "atlantis-"
	// unless they have a custom name
	atlantisName := "atlantis-" + daplaTeam.Slug
	if config.CustomName != nil {
		atlantisName = *config.CustomName
	}

	if err := r.reconcileGoogleResources(ctx, client, daplaTeam.Slug, atlantisName, r.config.AtlantisNamespace, log.WithField("atlantis_subresource", "google")); err != nil {
		return fmt.Errorf("reconcile google resources: %w", err)
	}

	resp, err := client.Atlantis().GetTeamAtlantisWebhookSecret(ctx, &protoapi.GetTeamAtlantisWebhookSecretRequest{
		TeamSlug: daplaTeam.Slug,
	})
	if err != nil {
		return err
	}
	webhookSecret := resp.GetWebhookSecret()
	if webhookSecret == "" {
		log.Debug("creating webhook secret")
		webhookSecret, err = createWebhookSecret(ctx, client, daplaTeam.Slug)
		if err != nil {
			return fmt.Errorf("create webhook secret: %w", err)
		}
	}

	reconcileConfig := kubernetesConfig{
		webhookSecret: webhookSecret,
		customImage:   config.GetCustomImage(),
		resources:     config.GetResources(),
		diskSize:      config.GetDiskSize(),
		repoConfig:    config.RepoConfig,
		repoAllowList: []string{
			"github.com/statisticsnorway/" + daplaTeam.Slug + "-iac",
		},
	}
	if err := r.reconcileKubernetesResources(ctx,
		atlantisName, r.config.AtlantisNamespace, reconcileConfig,
		log.WithField("atlantis_subresource", "kubernetes"),
	); err != nil {
		return fmt.Errorf("reconcile kubernetes resources: %w", err)
	}

	return nil
}

func createWebhookSecret(ctx context.Context, client *apiclient.APIClient, teamName string) (string, error) {
	randBytes := make([]byte, 128)
	_, err := rand.Read(randBytes)
	if err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	secretToken := fmt.Sprintf("%x", sha256.Sum256(randBytes))

	if _, err := client.Atlantis().SetTeamAtlantisWebhookSecret(ctx, &protoapi.SetTeamAtlantisWebhookSecretRequest{
		TeamSlug:      teamName,
		WebhookSecret: secretToken,
	}); err != nil {
		return "", fmt.Errorf("set atlantis webhook secret: %w", err)
	}

	return secretToken, nil
}

func (r *reconciler) updateConfig(ctx context.Context, client *apiclient.APIClient) error {
	config, err := client.Reconcilers().Config(ctx, &protoapi.ConfigReconcilerRequest{
		ReconcilerName: r.Name(),
	})
	if err != nil {
		return fmt.Errorf("get reconciler config: %w", err)
	}

	rc := reconcilerConfig{}

	for _, c := range config.Nodes {
		switch c.Key {
		case atlantisNamespaceConfigKey:
			rc.AtlantisNamespace = c.Value
		case atlantisProjectConfigKey:
			rc.AtlantisProject = c.Value
		case atlantisImageConfigKey:
			rc.AtlantisImage = c.Value
		case atlantisExtraEnvVarsConfigKey:
			value := strings.TrimSpace(c.Value)
			if c.Value == "" {
				rc.AtlantisExtraEnvVars = make(map[string]string)
				continue
			}
			pairs := strings.Split(value, ",")
			rc.AtlantisExtraEnvVars = make(map[string]string, len(pairs))
			for _, pair := range pairs {
				parts := strings.Split(strings.TrimSpace(pair), "=")
				if len(parts) != 2 {
					return fmt.Errorf("invalid extra env config part, should only contain one = delimiting the key and value: %q", pair)
				}
				rc.AtlantisExtraEnvVars[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
			}
		case memberGroupsConfigKey:
			if c.Value == "" {
				continue
			}
			rc.MemberGroups = strings.Split(c.Value, ",")
		case managerGroupsConfigKey:
			if c.Value == "" {
				continue
			}
			rc.ManagerGroups = strings.Split(c.Value, ",")
		case clusterResourceNameConfigKey:
			rc.ClusterResourceName = c.Value
		case tfStateProjectsConfigKey:
			if c.Value == "" {
				continue
			}
			entries := strings.Split(c.Value, ",")
			rc.TfstateProjects = make(map[string]string, len(entries))
			for _, entry := range entries {
				pair := strings.Split(entry, ":")
				if len(pair) != 2 {
					return fmt.Errorf("invalid entry: %s", entry)
				}
				rc.TfstateProjects[pair[0]] = pair[1]
			}
		case atlantisBaseDomainConfigKey:
			rc.AtlantisBaseDomain = c.Value
		case githubAppIdConfigKey:
			rc.GithubAppId = c.Value
		case logKubeDiffsConfigKey:
			rc.LogDiffs = strings.EqualFold(c.Value, "true")
		case artifactRegistryPrefixKey:
			rc.ArtifactRegistryPrefix = c.Value
		default:
			return fmt.Errorf("unknown config key %q", c.Key)
		}
	}

	if err := rc.Validate(); err != nil {
		return fmt.Errorf("validate config: %w", err)
	}

	if equality.Semantic.DeepEqual(rc, r.config) {
		return nil
	}

	k8sClient, knativeClient, err := r.createKubernetesClients(ctx, rc.ClusterResourceName)
	if err != nil {
		return fmt.Errorf("create kubernetes clients: %w", err)
	}

	r.k8sClient = k8sClient
	r.knServices = knativeClient
	r.config = rc
	return nil
}

func (c reconcilerConfig) Validate() error {
	fieldErrors := make(FieldsValidationError)
	setMissing := func(key string) { fieldErrors[key] = "missing value" }
	if im := c.AtlantisImage; im == "" {
		setMissing(atlantisImageConfigKey)
	} else if !strings.Contains(im, ":") {
		fieldErrors[atlantisImageConfigKey] = "invalid image ref, must be <image>:<tag>"
	}

	if project := c.AtlantisProject; project == "" {
		setMissing(atlantisProjectConfigKey)
	}

	if c.AtlantisNamespace == "" {
		setMissing(atlantisNamespaceConfigKey)
	}

	if c.ClusterResourceName == "" {
		setMissing(clusterResourceNameConfigKey)
	}

	if c.AtlantisBaseDomain == "" {
		setMissing(atlantisBaseDomainConfigKey)
	}

	if c.GithubAppId == "" {
		setMissing(githubAppIdConfigKey)
	}

	if len(fieldErrors) == 0 {
		return nil
	}

	return fieldErrors
}

func (r *reconciler) Delete(ctx context.Context, client *apiclient.APIClient, daplaTeam *protoapi.Team, log logrus.FieldLogger) error {
	log.Debug("Executing some action to delete the resource owned by this reconciler")

	return nil
}
