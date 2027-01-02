package configfile

import (
	"github.com/Usefused/cli/internal/pagination"
	"github.com/Usefused/cli/internal/ratelimitpolicy"
	"github.com/Usefused/cli/internal/retrypolicy"
	"github.com/Usefused/cli/internal/signaturepolicy"
	"github.com/Usefused/cli/internal/webhooklifecycle"
)

// ConfigKind defines the type of Fused config file.
type ConfigKind string

// ConfigAPIVersion identifies the declarative Fused schema version.
type ConfigAPIVersion string

const (
	APIVersionV1   ConfigAPIVersion = "fused/v1"
	KindWorkspace  ConfigKind       = "workspace"
	KindServices   ConfigKind       = "services"
	KindUnifiedApp ConfigKind       = "unified_app"
	KindGrant      ConfigKind       = "grant"
)

// BaseConfig represents the fields common to all Fused configs.
type BaseConfig struct {
	APIVersion ConfigAPIVersion `json:"apiVersion"`
	Kind       ConfigKind       `json:"kind,omitempty"`
	// Type gives scoped service documents a first-class identity distinct from the aggregate workspace file.
	Type ConfigKind `json:"type,omitempty"`
}

// WorkspaceConfig represents the desired state for a Fused workspace allowlist.
type WorkspaceConfig struct {
	BaseConfig
	Services     map[string]WorkspaceService     `json:"services"`
	Buckets      map[string]WorkspaceBucket      `json:"buckets,omitempty"`
	Deprecations []WorkspaceDeprecationDirective `json:"deprecations,omitempty"`
}

// WorkspaceBucket declares only generic named secrets referenced by bucket-scoped resources;
// provider credentials remain operational Engine bucket state.
type WorkspaceBucket struct {
	Secrets map[string]string `json:"secrets,omitempty"`
}

// WorkspaceService represents service versions enabled for a workspace.
type WorkspaceService struct {
	ServiceID string `json:"service_id,omitempty"`
	// Public controls Registry-level service visibility via updateServicePublic.
	// true  -> service page is visible to all Registry consumers (owner only).
	// false -> service is private to this workspace's account.
	// Omitted for third-party services (non-owners cannot set this field).
	Public *bool `json:"public,omitempty"`
	// OwnerTeam assigns a workspace team slug as the approving owner of this service.
	OwnerTeam *string `json:"owner_team,omitempty"`
	// Versions is one entry per enabled version: its identity (Version, plus
	// the Engine-resolved ServiceVersionID once known), any per-version
	// override of Public/ExecutionPolicy, and the connection profiles scoped
	// to it.
	Versions []WorkspaceServiceVersion `json:"versions,omitempty"`
	// ExecutionPolicy is the default applied to every version in Versions
	// unless that version sets its own ExecutionPolicy override.
	ExecutionPolicy *ExecutionPolicy `json:"execution_policy,omitempty"`
}

// WorkspaceServiceVersion is one version a service enables, along with
// everything scoped to just that version.
type WorkspaceServiceVersion struct {
	Version string `json:"version"`
	// ServiceVersionID is the Engine-resolved immutable ID for Version, kept
	// alongside it so CLI/CI can re-apply without a fresh registry lookup
	// that could drift under a reused version label.
	ServiceVersionID string `json:"service_version_id,omitempty"`
	// Public controls Registry-level visibility for just this version via
	// UpdateServiceVersionPublicStatus (owner only).
	Public *bool `json:"public,omitempty"`
	// ExecutionPolicy overrides the service-level default for just this
	// version. Nil means "use the service-level default unchanged".
	ExecutionPolicy *ExecutionPolicy `json:"execution_policy,omitempty"`
	// ConnectionProfiles is intentionally raw in the CLI: Engine owns full
	// validation, while CLI only resolves local env refs before apply.
	ConnectionProfiles []map[string]interface{} `json:"connection_profiles,omitempty"`
}

// ExecutionPolicy holds service-level or version-level transport policy overrides.
type ExecutionPolicy struct {
	// Public, when true, publishes the rate_limit, retry, and pagination
	// settings through the Registry publish API so downstream consumers inherit
	// these provider-declared limits.
	Public      *bool             `json:"public,omitempty"`
	RateLimit   *RateLimitConfig  `json:"rate_limit,omitempty"`
	Retry       *RetryConfig      `json:"retry,omitempty"`
	RetryConfig *RetryConfig      `json:"retry_config,omitempty"`
	TimeoutMs   *int              `json:"timeout_ms,omitempty"`
	Pagination  *PaginationConfig `json:"pagination,omitempty"`
	// BaseURL overrides a wrong or missing spec-derived base_url for this
	// service (or, on one WorkspaceServiceVersion's own ExecutionPolicy
	// override, just that version).
	BaseURL *string `json:"base_url,omitempty"`
	// ServerVariables binds reviewed OpenAPI server-template variables without
	// requiring an authentication profile.
	ServerVariables map[string]string `json:"server_variables,omitempty"`
	// EventExtractionPath and IncomingWebhookConfig define how the provider
	// signs outbound webhooks without carrying any signing secret values.
	EventExtractionPath   *string        `json:"event_extraction_path,omitempty"`
	IncomingWebhookConfig *WebhookVerify `json:"incoming_webhook_config,omitempty"`
	// AfterHooks declares workspace-local post-call response hooks (for example PII tokenization)
	// evaluated in declaration order; never published to the Registry.
	AfterHooks []AfterHookPolicy `json:"after_hooks,omitempty"`
	Reset      bool              `json:"reset,omitempty"`
}

// AfterHookPolicy declares one workspace-local post-call response hook evaluated by Engine.
type AfterHookPolicy struct {
	Kind      string          `json:"kind"`
	MCPOnly   *bool           `json:"mcp_only,omitempty"`
	Fields    map[string]bool `json:"fields,omitempty"`
	Service   string          `json:"service,omitempty"`
	OnFailure string          `json:"on_failure,omitempty"`
}

// WebhookVerify is the provider-declared verification recipe: auth mechanism
// and where to find the signature. It intentionally carries no secret values.
type WebhookVerify struct {
	AuthType            string                   `json:"auth_type,omitempty"`
	AuthLocation        string                   `json:"auth_location,omitempty"`
	AuthKeyName         string                   `json:"auth_key_name,omitempty"`
	SignatureHeader     string                   `json:"signature_header,omitempty"`
	VerificationHeaders []string                 `json:"verification_headers,omitempty"`
	SignaturePolicy     *signaturepolicy.Config  `json:"signature_policy,omitempty"`
	Lifecycle           *webhooklifecycle.Config `json:"lifecycle,omitempty"`
}

// PaginationConfig aliases the shared transport contract so workspace files and
// Registry projections transport the exact same shape without duplicated mappings.
type PaginationConfig = pagination.Config

// RateLimitConfig aliases the canonical transport contract.
type RateLimitConfig = ratelimitpolicy.Config

// RetryConfig aliases the canonical retry transport contract.
type RetryConfig = retrypolicy.Config

// ConnectMaterial carries apply-time-resolved values Engine never re-derives itself.
type ConnectMaterial struct {
	BindingValues map[string]string
}

// WorkspaceDeprecationDirective keeps deprecation as explicit config intent,
// rather than an apply-time decision hidden behind a removal flag.
type WorkspaceDeprecationDirective struct {
	ServiceID   string `json:"service_id"`
	Version     string `json:"version,omitempty"`
	EffectiveAt string `json:"effective_at"`
	Reason      string `json:"reason,omitempty"`
	// Replacement records an optional TypeScript replacement hint without altering Engine's strict JSON wire schema.
	Replacement string `json:"-"`
}

// AppConfig carries the immutable, credential-free declaration for a Capability App (kind: unified_app).
type AppConfig struct {
	BaseConfig
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description,omitempty"`
	Language    string `json:"language,omitempty"`
	// Bucket remains optional for backward-compatible Engine planning while v1 Capability Apps bind buckets at Execution Token issuance.
	Bucket string `json:"bucket,omitempty"`
	// Source holds TypeScript capability source compiled by Engine during plan.
	Source string `json:"source,omitempty"`
	// OwnerTeam assigns a workspace team slug as the owner of this Capability App family.
	OwnerTeam string                `json:"owner_team,omitempty"`
	Services  map[string]AppService `json:"services,omitempty"`
}

// UnifiedAppConfig aliases AppConfig for capability app callers.
type UnifiedAppConfig = AppConfig

// AppService represents the requested immutable provider version and
// selected surface used internally by a Capability App.
type AppService struct {
	Version    string            `json:"version"`
	Operations []string          `json:"operations,omitempty"`
	SelectAll  bool              `json:"select_all,omitempty"`
	Auth       *AppAuth          `json:"auth,omitempty"`
	Connect    *AppConnect       `json:"connect,omitempty"`
	Injections []InjectionConfig `json:"injections,omitempty"`
}

// InjectionConfig injects a value into a specific location of a request at
// runtime. The Value field supports dynamic interpolation via ${...} tags.
type InjectionConfig struct {
	Value    string `json:"value"`
	Location string `json:"location"`
	Name     string `json:"name"`
	Mode     string `json:"mode,omitempty"`
}

// AppAuth selects a Registry-declared scheme; credential material stays
// in the bucket or user connection and is never accepted in app config.
type AppAuth struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
	// Ref reuses one exact OAuth/OIDC application credential family from the
	// runtime bucket without copying secrets into app config or plan state.
	Ref string `json:"ref,omitempty"`
}

// AppConnect narrows OAuth/OIDC consent without carrying tokens or
// provider application secrets in source control.
type AppConnect struct {
	Scopes []string `json:"scopes,omitempty"`
}

// GrantClaimRule expresses one non-regex declarative JWT claim predicate in a Grant config.
type GrantClaimRule struct {
	Claim  string   `json:"claim,omitempty"`
	Path   []string `json:"path,omitempty"`
	Op     string   `json:"op"`
	Value  any      `json:"value,omitempty"`
	Values []any    `json:"values,omitempty"`
}

// GrantOIDCBindingConfig declares one OIDC workload/actor trust binding inside a declarative Grant config.
type GrantOIDCBindingConfig struct {
	Name                  string           `json:"name"`
	OIDCProviderID        string           `json:"oidc_provider_id"`
	ClaimRules            []GrantClaimRule `json:"claim_rules"`
	ActorProviderID       string           `json:"actor_provider_id,omitempty"`
	ActorExpectedAudience string           `json:"actor_expected_audience,omitempty"`
	ActorClaimRules       []GrantClaimRule `json:"actor_claim_rules,omitempty"`
	ActorEndUserRefClaim  string           `json:"actor_end_user_ref_claim,omitempty"`
	MaxTTLOverrideSec     *int             `json:"max_ttl_override_sec,omitempty"`
	Enabled               *bool            `json:"enabled,omitempty"`
}

// GrantConfig represents the desired state for a secret-free Fused Execution Grant (kind: grant).
type GrantConfig struct {
	BaseConfig
	Name               string                   `json:"name"`
	OwnerTeam          string                   `json:"owner_team,omitempty"`
	DefaultBucket      string                   `json:"default_bucket,omitempty"`
	DefaultBucketID    string                   `json:"default_bucket_id,omitempty"`
	ServiceBuckets     map[string]string        `json:"service_buckets,omitempty"`
	WebhookBuckets     map[string]string        `json:"webhook_buckets,omitempty"`
	Allow              []string                 `json:"allow,omitempty"`
	Events             []string                 `json:"events,omitempty"`
	Transports         []string                 `json:"transports,omitempty"`
	VersionPins        map[string]string        `json:"version_pins,omitempty"`
	BindingMode        string                   `json:"binding_mode,omitempty"`
	ActorMode          string                   `json:"actor_mode,omitempty"`
	DefaultTTLSec      *int                     `json:"default_ttl_sec,omitempty"`
	MaxTTLSec          *int                     `json:"max_ttl_sec,omitempty"`
	CapTTLToSubjectExp *bool                    `json:"cap_ttl_to_subject_exp,omitempty"`
	AllowStaticTokens  *bool                    `json:"allow_static_tokens,omitempty"`
	AllowDeveloperMint *bool                    `json:"allow_developer_mint,omitempty"`
	CanDelegate        *bool                    `json:"can_delegate,omitempty"`
	MaxChildTTLSec     *int                     `json:"max_child_ttl_sec,omitempty"`
	RateLimitRPM       *int                     `json:"rate_limit_rpm,omitempty"`
	ConcurrencyLimit   *int                     `json:"concurrency_limit,omitempty"`
	OIDCBindings       []GrantOIDCBindingConfig `json:"oidc_bindings,omitempty"`
}

// ServiceSourceDiscovery configures either endpoint-only registration (Skip) or authenticated remote URL discovery during spec import.
type ServiceSourceDiscovery struct {
	Skip   bool   `json:"skip,omitempty"`
	Secret string `json:"secret,omitempty"`
	Bucket string `json:"bucket,omitempty"`
	Header string `json:"header,omitempty"`
}

// ParsedConfig is a container for the parsed configuration.
type ParsedConfig struct {
	Kind           ConfigKind
	Path           string
	ConfigKey      string
	SourceHash     string
	Workspace      *WorkspaceConfig
	UnifiedApp     *UnifiedAppConfig
	Grant          *GrantConfig
	ServiceSources []ServiceSourceDecl `json:"-"`
}

// Run represents a set of parsed configs loaded for a CLI execution.
type Run struct {
	Configs []*ParsedConfig
	// SourcePaths tracks every local config file loaded into this run, preserving
	// multi-file counts even when multiple service files merge into one workspace payload.
	SourcePaths []string
}
