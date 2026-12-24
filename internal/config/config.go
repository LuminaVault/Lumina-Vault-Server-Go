// Package config loads the server configuration from the same environment
// variables the Swift server reads, so the sealed api-env-* secrets and the
// infra values files serve both images unchanged. Every env tag here must be
// KeyToEnv of a key in docs/migration/config-keys.txt (enforced by a test);
// LV_GO_JOBS and TTS_BASE_URL are the only Go-only names.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/caarlos0/env/v11"
)

type Config struct {
	PostgresHost     string `env:"POSTGRES_HOST" envDefault:"localhost"`
	PostgresPort     int    `env:"POSTGRES_PORT" envDefault:"5432"`
	PostgresUser     string `env:"POSTGRES_USER"`
	PostgresPassword string `env:"POSTGRES_PASSWORD"`
	PostgresDatabase string `env:"POSTGRES_DATABASE"`
	FluentEnabled    bool   `env:"FLUENT_ENABLED" envDefault:"true"`

	JWTHMACSecret  string `env:"JWT_HMAC_SECRET"`
	JWTKID         string `env:"JWT_KID"`
	JWTHMACSecrets string `env:"JWT_HMAC_SECRETS"`

	// The bootstrap-admin subcommand's inputs (CLI/BootstrapAdminCommand.swift).
	BootstrapAdminEmail    string `env:"BOOTSTRAP_ADMIN_EMAIL"`
	BootstrapAdminPassword string `env:"BOOTSTRAP_ADMIN_PASSWORD"`
	BootstrapAdminUsername string `env:"BOOTSTRAP_ADMIN_USERNAME" envDefault:"admin"`

	LVSecretMasterKey string `env:"LV_SECRET_MASTER_KEY"`
	LVEnvironment     string `env:"LV_ENVIRONMENT"`

	CORSAllowedOrigins []string `env:"CORS_ALLOWED_ORIGINS" envSeparator:","`

	OTelEnabled     bool   `env:"OTEL_ENABLED"`
	OTelServiceName string `env:"OTEL_SERVICE_NAME" envDefault:"luminavault-api"`
	LogLevel        string `env:"LOG_LEVEL" envDefault:"info"`

	RedisURL string `env:"REDIS_URL"`
	// RateLimitStorageKind is rateLimit.storageKind: "redis" or anything else for
	// memory. Go implements memory only (P10).
	RateLimitStorageKind string `env:"RATE_LIMIT_STORAGE_KIND"`

	// Wave 2 apple/devices/reminders.
	APNSBundleID                    string `env:"APNS_BUNDLE_ID"`
	EmbeddingProvider               string `env:"EMBEDDING_PROVIDER" envDefault:"deterministic"`
	EmbeddingMonthlyTokenCapDefault int64  `env:"EMBEDDING_MONTHLY_TOKEN_CAP_DEFAULT" envDefault:"2000000"`
	HermesDefaultModel              string `env:"HERMES_DEFAULT_MODEL" envDefault:"hermes-3"`
	// Embedding chain (internal/embedding). The OpenAI and OpenRouter keys are the
	// LLM routing's own, so there is no second secret to seal. Note the sealed
	// LLM_PROVIDER_OPENAI_APIKEY is not LLM_PROVIDER_OPENAI_API_KEY: Swift's registry
	// reads only the latter for embeddings, so Go does too.
	EmbeddingFallbackChain     string `env:"EMBEDDING_FALLBACK_CHAIN"`
	EmbeddingNomicAPIKey       string `env:"EMBEDDING_NOMIC_API_KEY"`
	EmbeddingOpenRouterBaseURL string `env:"EMBEDDING_OPEN_ROUTER_BASE_URL"`
	EmbeddingOpenRouterModel   string `env:"EMBEDDING_OPEN_ROUTER_MODEL"`
	LLMOpenAIAPIKey            string `env:"LLM_PROVIDER_OPENAI_API_KEY"`
	LLMOpenAIBaseURL           string `env:"LLM_PROVIDER_OPENAI_BASE_URL"`
	LLMOpenRouterAPIKey        string `env:"LLM_PROVIDER_OPEN_ROUTER_API_KEY"`
	LLMOpenRouterAPIKeyLegacy  string `env:"LLM_PROVIDER_OPENROUTER_APIKEY"`
	OpenRouterAPIKey           string `env:"OPENROUTER_API_KEY"`
	OpenRouterFallbackAPIKey   string `env:"OPENROUTER_FALLBACK_API_KEY"`
	// Calendar and Gmail (calendar, mail modules): oauth.googleCalendar.* and meeting.brief.maxDistance.
	GoogleCalendarClientID     string  `env:"OAUTH_GOOGLE_CALENDAR_CLIENT_ID"`
	GoogleCalendarClientSecret string  `env:"OAUTH_GOOGLE_CALENDAR_CLIENT_SECRET"`
	GoogleCalendarRedirectURI  string  `env:"OAUTH_GOOGLE_CALENDAR_REDIRECT_URI"`
	MeetingBriefMaxDistance    float64 `env:"MEETING_BRIEF_MAX_DISTANCE" envDefault:"0.4"`
	// J2 job switches, raw: read as Swift's reader.bool(default: true).
	LearnedDigestEnabled string `env:"LEARNED_DIGEST_ENABLED" envDefault:"true"`
	MeetingBriefEnabled  string `env:"MEETING_BRIEF_ENABLED" envDefault:"true"`
	// EmbeddingReembedService (App+build.swift), raw; read in cmd/App/jobs_j2.go.
	EmbeddingReembedEnabled        string `env:"EMBEDDING_REEMBED_ENABLED" envDefault:"false"`
	EmbeddingHealEnabled           string `env:"EMBEDDING_HEAL_ENABLED" envDefault:"true"`
	EmbeddingReembedBatchSize      string `env:"EMBEDDING_REEMBED_BATCH_SIZE" envDefault:"50"`
	EmbeddingReembedPauseMS        string `env:"EMBEDDING_REEMBED_PAUSE_MILLISECONDS" envDefault:"2000"`
	EmbeddingHealIntervalMinutes   string `env:"EMBEDDING_HEAL_INTERVAL_MINUTES" envDefault:"10"`
	EmbeddingHealMaxBackoffMinutes string `env:"EMBEDDING_HEAL_MAX_BACKOFF_MINUTES" envDefault:"60"`
	// KnowledgeExtractionWorker: Swift compares the lowercased string with "true".
	KnowledgeGraphWorkerEnabled          string `env:"KNOWLEDGE_GRAPH_WORKER_ENABLED" envDefault:"true"`
	KnowledgeGraphModelExtractionEnabled string `env:"KNOWLEDGE_GRAPH_MODEL_EXTRACTION_ENABLED" envDefault:"false"`
	// SynthesisWorker: off unless the lowercased string is "true".
	SynthesisWorkerEnabled string `env:"SYNTHESIS_WORKER_ENABLED" envDefault:"false"`
	// Shared feed aggregator for the news ticker (news module). Raw strings:
	// the module splits FEEDS_DEFAULT_FEEDS exactly as Swift does.
	FeedsBaseURL      string `env:"FEEDS_BASE_URL"`
	FeedsDefaultFeeds string `env:"FEEDS_DEFAULT_FEEDS"`

	// Image embeddings (vision module): vision.embed.*. The sealed api-env spells the
	// key VISION_EMBED_PROVIDER_COHERE_APIKEY. Swift's encoder reads only _API_KEY, and
	// so does Go: until someone seals that name, both answer 503 (see cutover-log).
	// Speech to text (internal/modules/voice). An empty base URL means the in-cluster
	// whisper; there is deliberately no default here, so the URL lives in one place.
	TranscribeProvider            string  `env:"TRANSCRIBE_PROVIDER" envDefault:"openai_compatible"`
	TranscribeOpenAIBaseURL       string  `env:"TRANSCRIBE_PROVIDER_OPENAI_BASE_URL"`
	TranscribeOpenAIAPIKey        string  `env:"TRANSCRIBE_PROVIDER_OPENAI_API_KEY"`
	TranscribeOpenAIModel         string  `env:"TRANSCRIBE_PROVIDER_OPENAI_MODEL"`
	TranscribeOpenAIMtokPerSecond float64 `env:"TRANSCRIBE_RATECARD_OPENAI_MTOK_PER_SECOND"`
	TranscribeOpenAIImputedPerMin float64 `env:"TRANSCRIBE_RATECARD_OPENAI_IMPUTED_USD_PER_AUDIO_MINUTE"`
	TranscribeStubText            string  `env:"TRANSCRIBE_STUB_TEXT" envDefault:"stub transcript"`
	TranscribeStubLanguage        string  `env:"TRANSCRIBE_STUB_LANGUAGE" envDefault:"en"`
	TranscribeStubConfidence      float64 `env:"TRANSCRIBE_STUB_CONFIDENCE" envDefault:"0.95"`
	TranscribeStubDurationSeconds float64 `env:"TRANSCRIBE_STUB_DURATION_SECONDS" envDefault:"30"`
	// TTSBaseURL is Go-only and turns /v1/tts on: a self-hosted, OpenAI-shaped speech
	// service, base URL with its version prefix. See cmd/App/main.go.
	TTSBaseURL                     string  `env:"TTS_BASE_URL"`
	TTSDefaultModel                string  `env:"TTS_DEFAULT_MODEL" envDefault:"tts-1"`
	VisionEmbedProvider            string  `env:"VISION_EMBED_PROVIDER" envDefault:"cohere"`
	VisionEmbedProviderCohereKey   string  `env:"VISION_EMBED_PROVIDER_COHERE_API_KEY"`
	VisionEmbedProviderCohereURL   string  `env:"VISION_EMBED_PROVIDER_COHERE_BASE_URL" envDefault:"https://api.cohere.com"`
	VisionEmbedProviderCohereModel string  `env:"VISION_EMBED_PROVIDER_COHERE_MODEL" envDefault:"embed-image-v3.0"`
	VisionEmbedStubDim             int     `env:"VISION_EMBED_STUB_DIM" envDefault:"1024"`
	VisionEmbedStubFill            float64 `env:"VISION_EMBED_STUB_FILL" envDefault:"0.1"`
	VisionEmbedStubModel           string  `env:"VISION_EMBED_STUB_MODEL" envDefault:"stub-clip"`
	VisionEmbedStubSourceWidth     int     `env:"VISION_EMBED_STUB_SOURCE_WIDTH" envDefault:"768"`
	VisionEmbedStubSourceHeight    int     `env:"VISION_EMBED_STUB_SOURCE_HEIGHT" envDefault:"768"`

	// Sign-in flows (auth, wave 8B). A provider is mounted only when its client id
	// holds at least one comma-separated audience. SMS_KIND is "logging" or
	// "twilio". PHONE_FIXED_OTP and MAGIC_FIXED_OTP pin the code for tests; Swift
	// weakness, kept: set in production they let anyone sign in as any number or
	// address.
	OAuthAppleClientID  string `env:"OAUTH_APPLE_CLIENT_ID"`
	OAuthGoogleClientID string `env:"OAUTH_GOOGLE_CLIENT_ID"`
	SMSKind             string `env:"SMS_KIND" envDefault:"logging"`
	TwilioAccountSID    string `env:"TWILIO_ACCOUNT_SID"`
	TwilioAuthToken     string `env:"TWILIO_AUTH_TOKEN"`
	TwilioFromNumber    string `env:"TWILIO_FROM_NUMBER"`
	PhoneFixedOTP       string `env:"PHONE_FIXED_OTP"`
	MagicFixedOTP       string `env:"MAGIC_FIXED_OTP"`

	// Team invitations (teams module): makeTeamInvitationSender's inputs.
	EmailKind         string `env:"EMAIL_KIND" envDefault:"logging"`
	EmailResendAPIKey string `env:"EMAIL_RESEND_API_KEY"`
	EmailFromAddress  string `env:"EMAIL_FROM_ADDRESS"`
	EmailReplyTo      string `env:"EMAIL_REPLY_TO"`
	TeamInviteBaseURL string `env:"TEAM_INVITE_BASE_URL" envDefault:"http://localhost:5173"`
	// MCPPublicBaseURL is mcp.publicBaseUrl, the base of the /v1/mcp URL in agent
	// connection setup snippets. Empty falls back to IngestionPublicBaseURL, then
	// to https://api.luminavault.com (App+build).
	MCPPublicBaseURL       string `env:"MCP_PUBLIC_BASE_URL"`
	IngestionPublicBaseURL string `env:"INGESTION_PUBLIC_BASE_URL"`
	// RecapThemesEnabled is recap.themesEnabled: the model-written card of
	// /v1/me/recap/period (me module). Off reports it as disabled.
	RecapThemesEnabled bool `env:"RECAP_THEMES_ENABLED" envDefault:"true"`

	// Community board (community module). Raw strings: the module reads them
	// with Swift's flag() rules, so "0" and "off" are off too.
	CommunityEnabled        string `env:"COMMUNITY_ENABLED"`
	CommunityPostingEnabled string `env:"COMMUNITY_POSTING_ENABLED" envDefault:"true"`
	// DailyPostWorker: community.dailyPost.enabled and .hourUtc.
	CommunityDailyPostEnabled string `env:"COMMUNITY_DAILY_POST_ENABLED" envDefault:"false"`
	CommunityDailyPostHourUTC string `env:"COMMUNITY_DAILY_POST_HOUR_UTC" envDefault:"12"`
	AdminToken                string `env:"ADMIN_TOKEN"`

	// Wave 7B admin. /internal/metrics is 404 without METRICS_SECRET; usage_events
	// retention is off at 0 days.
	MetricsSecret                 string `env:"METRICS_SECRET"`
	UsageEventsRetentionDays      int    `env:"USAGE_EVENTS_RETENTION_DAYS" envDefault:"0"`
	UsageEventsRetentionBatchSize int    `env:"USAGE_EVENTS_RETENTION_BATCH_SIZE" envDefault:"5000"`

	// hermes.central.* (system module, /v1/system/hermes).
	HermesCentralContainerName string `env:"HERMES_CENTRAL_CONTAINER_NAME" envDefault:"luminavault-hermes"`
	HermesCentralRegistryImage string `env:"HERMES_CENTRAL_REGISTRY_IMAGE" envDefault:"ghcr.io/luminavault/luminavault-hermes"`
	HermesCentralChannelTag    string `env:"HERMES_CENTRAL_CHANNEL_TAG" envDefault:"latest"`
	HermesCentralTempName      string `env:"HERMES_CENTRAL_TEMP_CONTAINER_NAME" envDefault:"luminavault-hermes-next"`
	HermesCentralVolumePath    string `env:"HERMES_CENTRAL_VOLUME_PATH" envDefault:"/app/data/hermes"`
	HermesCentralPort          int    `env:"HERMES_CENTRAL_PORT" envDefault:"8642"`
	HermesCentralTempPort      int    `env:"HERMES_CENTRAL_TEMP_PORT" envDefault:"8643"`
	// hermes.perTenant.network, shared with the container manager.
	HermesCentralNetwork string `env:"HERMES_PER_TENANT_NETWORK" envDefault:"luminavault-hermes-net"`

	// WASM plugin runner and artifact store (marketplace module).
	PluginRunnerURL          string `env:"PLUGIN_RUNNER_URL" envDefault:"http://plugin-runner:8090"`
	PluginRunnerToken        string `env:"PLUGIN_RUNNER_TOKEN"`
	PluginArtifactRoot       string `env:"PLUGIN_ARTIFACT_ROOT" envDefault:"/app/data/plugin-artifacts"`
	PluginArtifactSigningKey string `env:"PLUGIN_ARTIFACT_SIGNING_KEY"`

	// VaultRootPath holds tenants/<UUID>/{raw,wiki,memories} on the shared PVC.
	VaultRootPath string `env:"VAULT_ROOT_PATH" envDefault:"/tmp/luminavault"`
	// storage.minFreeBytes and storage.minFreeRatio: internal/diskguard's floors
	// and Swift's defaults (3 GiB, 10%). Zero switches a floor off.
	StorageMinFreeBytes int64   `env:"STORAGE_MIN_FREE_BYTES" envDefault:"3221225472"`
	StorageMinFreeRatio float64 `env:"STORAGE_MIN_FREE_RATIO" envDefault:"0.10"`
	// storage.quota.*: per-tenant ceilings on ingestion, Swift's defaults (5 GiB,
	// 100 GiB, 1 TiB, 1 GiB). 0 denies growth; a negative value is unlimited.
	StorageQuotaEnabled       bool  `env:"STORAGE_QUOTA_ENABLED" envDefault:"true"`
	StorageQuotaTrialBytes    int64 `env:"STORAGE_QUOTA_TRIAL_BYTES" envDefault:"5368709120"`
	StorageQuotaProBytes      int64 `env:"STORAGE_QUOTA_PRO_BYTES" envDefault:"107374182400"`
	StorageQuotaUltimateBytes int64 `env:"STORAGE_QUOTA_ULTIMATE_BYTES" envDefault:"1099511627776"`
	StorageQuotaFreeBytes     int64 `env:"STORAGE_QUOTA_FREE_BYTES" envDefault:"1073741824"`

	// Wave 3 account/health. HermesDataRoot holds profiles/<id>/ (account
	// deletion soft-renames it). BillingEnforcementEnabled stays a string:
	// Swift enables it only when it lowercases to "true" (entitlement package).
	HermesDataRoot            string `env:"HERMES_DATA_ROOT" envDefault:"/app/data/hermes"`
	BillingEnforcementEnabled string `env:"BILLING_ENFORCEMENT_ENABLED" envDefault:"false"`

	// Wave 7A billing. An empty webhook secret makes the RevenueCat webhook a 500,
	// as in Swift. BillingTierOverrideEmails is TierOverrideAllowlist's
	// `email=tier,...` (read by auth when token minting moves). Cold storage
	// defaults to <VAULT_ROOT_PATH>/cold-storage (ColdStoragePath). The lapse
	// archiver only logs what it would do until LV_LAPSE_DRY_RUN is false.
	RevenueCatWebhookSecret   string `env:"REVENUECAT_WEBHOOK_SECRET"`
	BillingTierOverrideEmails string `env:"BILLING_TIER_OVERRIDE_EMAILS"`
	BillingColdStoragePath    string `env:"BILLING_COLD_STORAGE_PATH"`
	LapseDryRun               bool   `env:"LV_LAPSE_DRY_RUN" envDefault:"true"`

	// Wave 8C passkeys (WebAuthnService). Enabled is a string: Swift turns it on only
	// when it lowercases to "true". The origin is a comma-separated list
	// (passkey.ParseOrigins). Changing the RP id or an origin strands every
	// registered passkey.
	WebAuthnEnabled            string `env:"WEBAUTHN_ENABLED" envDefault:"false"`
	WebAuthnRelyingPartyID     string `env:"WEBAUTHN_RELYING_PARTY_ID"`
	WebAuthnRelyingPartyName   string `env:"WEBAUTHN_RELYING_PARTY_NAME" envDefault:"LuminaVault"`
	WebAuthnRelyingPartyOrigin string `env:"WEBAUTHN_RELYING_PARTY_ORIGIN"`

	// Job J1 (internal/workers). AccountDeletionPurgeAfterDays is
	// account.deletion.purgeAfterDays, the recovery window before DeletedDataPurgeService
	// erases a deleted account's folders. RetrievalLeakReportSurfaceInsight is
	// retrieval.leakReport.surfaceInsight; only "true", in any case, turns it on.
	AccountDeletionPurgeAfterDays     int    `env:"ACCOUNT_DELETION_PURGE_AFTER_DAYS" envDefault:"30"`
	RetrievalLeakReportSurfaceInsight string `env:"RETRIEVAL_LEAK_REPORT_SURFACE_INSIGHT" envDefault:"false"`

	// Daily caps in million tokens, and the model the trial tier's soft cap degrades
	// to (usagemeter.Budgets). SelfImprovementEnabled is the operator's switch
	// (selfimprove.Activity).
	UsageFreeMtokDaily     float64 `env:"USAGE_FREE_MTOK_DAILY" envDefault:"1.0"`
	UsagePerSkillMtokDaily float64 `env:"USAGE_PER_SKILL_MTOK_DAILY" envDefault:"0.2"`
	UsageDegradeModel      string  `env:"USAGE_DEGRADE_MODEL" envDefault:"hermes-3-small"`
	SelfImprovementEnabled bool    `env:"SELF_IMPROVEMENT_ENABLED" envDefault:"true"`
	// SelfImprovementEconomyModel is selfImprovement.economyModel. Unset means
	// UsageDegradeModel, Swift's default for it; set but empty stays empty, which
	// the status route reports as no economy model. See LoadFrom.
	SelfImprovementEconomyModel string `env:"SELF_IMPROVEMENT_ECONOMY_MODEL"`
	// SkillsBuiltinScanEnabled is skills.builtinScan.enabled. Only "false", in any
	// case, turns the bundled skills off (skills.NewVaultCatalog).
	SkillsBuiltinScanEnabled string `env:"SKILLS_BUILTIN_SCAN_ENABLED" envDefault:"true"`

	// CerberusStudioEnabled is raw: workflows.Enabled reads it as Swift's reader.bool
	// does. Off unmounts /v1/workflows, /v1/workflow-templates and /v1/workflow-hooks.
	CerberusStudioEnabled string `env:"CERBERUS_STUDIO_ENABLED" envDefault:"true"`
	// cerberus.studio.globalDailyUsdMicros / globalMonthlyUsdMicros / workerCount:
	// WorkflowEngine's platform-wide managed spend caps and worker slots.
	CerberusStudioGlobalDailyUsdMicros   int64 `env:"CERBERUS_STUDIO_GLOBAL_DAILY_USD_MICROS" envDefault:"10000000"`
	CerberusStudioGlobalMonthlyUsdMicros int64 `env:"CERBERUS_STUDIO_GLOBAL_MONTHLY_USD_MICROS" envDefault:"100000000"`
	CerberusStudioWorkerCount            int   `env:"CERBERUS_STUDIO_WORKER_COUNT" envDefault:"4"`

	// Hermes tenant containers (wave 6D/6E). DockerBinaryPath is forked for every
	// container operation; in a pod with no docker each call fails as in Swift.
	DockerBinaryPath              string `env:"DOCKER_BINARY_PATH" envDefault:"/usr/bin/docker"`
	HermesPerTenantNetwork        string `env:"HERMES_PER_TENANT_NETWORK" envDefault:"luminavault-hermes-net"`
	HermesPerTenantImage          string `env:"HERMES_PER_TENANT_IMAGE" envDefault:"luminavault-hermes:local"`
	HermesPerTenantDataRootBase   string `env:"HERMES_PER_TENANT_DATA_ROOT_BASE" envDefault:"/app/data/hermes-tenants"`
	HermesPerTenantPortRangeStart int    `env:"HERMES_PER_TENANT_PORT_RANGE_START" envDefault:"9000"`
	HermesPerTenantPortRangeEnd   int    `env:"HERMES_PER_TENANT_PORT_RANGE_END" envDefault:"9500"`
	HermesPerTenantIdleTTLSeconds int    `env:"HERMES_PER_TENANT_IDLE_TTL_SECONDS" envDefault:"1800"`
	HermesPerTenantMemoryLimit    string `env:"HERMES_PER_TENANT_MEMORY_LIMIT" envDefault:"512m"`
	HermesPerTenantCPULimit       string `env:"HERMES_PER_TENANT_CPU_LIMIT" envDefault:"1.0"`
	// HermesAudioProxyBaseURL includes /v1; empty seeds no voice into containers.
	HermesAudioProxyBaseURL string `env:"HERMES_AUDIO_PROXY_BASE_URL"`
	// MnemosyneEnabled is raw: on when it lowercases to "true", as Swift reads it.
	MnemosyneEnabled string `env:"MNEMOSYNE_ENABLED" envDefault:"true"`
	// PhotonSidecarURL and PhotonSidecarToken reach the central iMessage sidecar.
	// The token also gates POST /v1/gateways/photon/inbound; empty disables it.
	PhotonSidecarURL   string `env:"PHOTON_SIDECAR_URL" envDefault:"http://photon-sidecar:8789"`
	PhotonSidecarToken string `env:"PHOTON_SIDECAR_TOKEN"`

	// JinaAPIKey is Jina's reader, tier-2 of link enrichment. Unset still calls it,
	// without the header, as in Swift.
	JinaAPIKey string `env:"JINA_API_KEY"`

	// APNS unlock pushes (apns package). APNSEnabled stays a string: Swift
	// enables it only when it lowercases to "true".
	APNSEnabled        string `env:"APNS_ENABLED" envDefault:"false"`
	APNSTeamID         string `env:"APNS_TEAM_ID"`
	APNSKeyID          string `env:"APNS_KEY_ID"`
	APNSPrivateKeyPath string `env:"APNS_PRIVATE_KEY_PATH"`
	APNSEnvironment    string `env:"APNS_ENVIRONMENT" envDefault:"development"`

	// BYO Hermes resolution (hermesresolve, ssrfguard). Strings, read with
	// Swift's lowercased() == "true". BYOHermesRequireHTTPS has no default here
	// because Swift's depends on LV_ENVIRONMENT; use its method.
	HermesGatewayURL string `env:"HERMES_GATEWAY_URL" envDefault:"http://hermes:8642"`
	// Wave 4F. Strings where Swift reads lowercased() != "false" or == "true".
	HermesAPIKey              string `env:"HERMES_API_KEY"`
	HermesStreamIdleTimeout   int    `env:"HERMES_STREAM_IDLE_TIMEOUT" envDefault:"60"`
	HermesToolVaultMapEnabled string `env:"HERMES_TOOL_VAULT_MAP_ENABLED" envDefault:"true"`
	RetrievalTelemetryEnabled string `env:"RETRIEVAL_TELEMETRY_ENABLED" envDefault:"true"`
	// capture.autoFile.enabled. Swift's key encodes as CAPTURE_AUTO_FILE_ENABLED, whatever
	// its comment says about CAPTURE_AUTOFILE_ENABLED, which it never reads.
	CaptureAutoFileEnabled string `env:"CAPTURE_AUTO_FILE_ENABLED"`
	// HermesGatewayKind picks hermesprofile.NewGateway: "filesystem" or "logging".
	HermesGatewayKind        string `env:"HERMES_GATEWAY_KIND" envDefault:"filesystem"`
	BYOHermesAllowPrivate    string `env:"BYO_HERMES_ALLOW_PRIVATE" envDefault:"false"`
	BYOHermesRequireHTTPSRaw string `env:"BYO_HERMES_REQUIRE_HTTPS"`
	BYOHermesAllowTailnet    string `env:"BYO_HERMES_ALLOW_TAILNET_HTTP" envDefault:"true"`
	// UserFetchAllowPrivate opens private ranges to the SSRF guard on pages and feeds a
	// user hands us (capture, RSS, Readwise, Raindrop). For local stacks and parity
	// only; production leaves it off.
	UserFetchAllowPrivate bool `env:"USER_FETCH_ALLOW_PRIVATE" envDefault:"false"`

	// MaxConcurrentStreamsPerUser is the ceiling on ratelimit.InFlightLimit for /v1/llm and /v1/query.
	MaxConcurrentStreamsPerUser int `env:"HTTP_MAX_CONCURRENT_STREAMS_PER_USER" envDefault:"3"`

	// Memory routes. HybridExecutionEnabled stays a string, read with Swift's
	// lowercased() == "true"; it mounts /v1/memory/local-sync.
	HybridExecutionEnabled   string  `env:"HYBRID_EXECUTION_ENABLED" envDefault:"true"`
	MemoryRelatedMaxDistance float64 `env:"MEMORY_RELATED_MAX_DISTANCE" envDefault:"0.45"`
	// MemoryKeepGateEnabled is memory.keepGate.enabled: "true" (any case) runs the
	// keep judge before MemoryIndexWorker stores a reply.
	MemoryKeepGateEnabled string `env:"MEMORY_KEEP_GATE_ENABLED" envDefault:"false"`

	// Chat (wave 5C). LocalExecutionToolBrokerEnabled is localExecution.toolBroker.enabled
	// and AutoSaveLinksEnabled autoSaveLinks.enabled, both read with lowercased() == "true".
	// ChatRetrievalMaxDistance is chat.retrieval.maxDistance (ChatGrounding's floor).
	// ChatHermesRunsBridgeURL is Go only: the Swift API that starts an escalated turn's
	// Hermes run (owner decision 1, option A) until wave 6C ports HermesRunsService.
	// Empty means no runs service, so chat never escalates, as Swift without one.
	LocalExecutionToolBrokerEnabled string  `env:"LOCAL_EXECUTION_TOOL_BROKER_ENABLED" envDefault:"true"`
	AutoSaveLinksEnabled            string  `env:"AUTO_SAVE_LINKS_ENABLED" envDefault:"true"`
	ChatRetrievalMaxDistance        float64 `env:"CHAT_RETRIEVAL_MAX_DISTANCE" envDefault:"0.6"`
	ChatHermesRunsBridgeURL         string  `env:"CHAT_HERMES_RUNS_BRIDGE_URL"`
	// QuickAssistantEnabled is Go only: Swift has no switch, so this is how the
	// Go port ships Quick Assistant dark. Read with strings.EqualFold(v, "true").
	QuickAssistantEnabled string `env:"QUICK_ASSISTANT_ENABLED" envDefault:"false"`
	// ChatAppActionsEnabled lets a plain chat turn that asks for an app change
	// (make a space, move a note) run on the Quick Assistant tool loop. It needs
	// QUICK_ASSISTANT_ENABLED too, and a client that declares chat.app_actions.
	ChatAppActionsEnabled string `env:"CHAT_APP_ACTIONS_ENABLED" envDefault:"false"`
	// ConnectedAppsEnabled is Go only: it ships connected apps (Lumina as an MCP
	// client to Norviq, Aaru, Khepri and Loci) dark. Read with
	// strings.EqualFold(v, "true"). The URLs below are each app's public MCP
	// endpoint; they are never user-supplied.
	ConnectedAppsEnabled      string `env:"CONNECTED_APPS_ENABLED" envDefault:"false"`
	ConnectedAppsNorviqMCPURL string `env:"CONNECTED_APPS_NORVIQ_MCP_URL" envDefault:"https://mcp.norviq.org/mcp"`
	ConnectedAppsAaruMCPURL   string `env:"CONNECTED_APPS_AARU_MCP_URL" envDefault:"https://api.aaruapp.com/v1/mcp"`
	ConnectedAppsKhepriMCPURL string `env:"CONNECTED_APPS_KHEPRI_MCP_URL" envDefault:"https://www.kheprios.com/mcp"`
	ConnectedAppsLociMCPURL   string `env:"CONNECTED_APPS_LOCI_MCP_URL" envDefault:"https://api.lociai.fyi/mcp"`
	// MCPOAuthEnabled is Go only: OAuth sign-in for /v1/mcp (docs/mcp-oauth.md),
	// dark by default. Read with strings.EqualFold(v, "true"). It needs
	// MCP_PUBLIC_BASE_URL (the issuer) and WEB_APP_BASE_URL, the web app that
	// serves the consent page at /oauth/consent. Off, no OAuth route is mounted
	// and tokens it issued stop working.
	MCPOAuthEnabled string `env:"MCP_OAUTH_ENABLED" envDefault:"false"`
	WebAppBaseURL   string `env:"WEB_APP_BASE_URL"`
	// VaultGitEnabled turns on per-tenant vault history (backlog E4,
	// internal/vaultgit): the committer, VaultGitSweep and VaultGitGC.
	VaultGitEnabled string `env:"VAULT_GIT_ENABLED" envDefault:"false"`
	// GitHubSyncEnabled is Go only: GitHub sync (spec 2026-11-19-e4-github-sync),
	// dark by default. It needs VAULT_GIT_ENABLED and the GitHub App below; the
	// keys are checked only when it is on (internal/githubsync.SettingsFrom).
	// On, every API process pushes a vault's commits as they are made, takes
	// GitHub's webhooks at POST /v1/webhooks/github (signed with
	// GITHUB_APP_WEBHOOK_SECRET; without it every delivery is a 500) and
	// pulls what they announce. Three jobs (LV_GO_JOBS): GitHubSyncSweep
	// catches what a restart missed, GitHubSyncPoll asks GitHub for each
	// branch's tip every GITHUB_SYNC_POLL_INTERVAL (the only way a change
	// arrives where webhooks do not, as on staging), GitHubSyncPurge drops
	// delivery records after 7 days.
	GitHubSyncEnabled      string `env:"GITHUB_SYNC_ENABLED" envDefault:"false"`
	GitHubAppID            string `env:"GITHUB_APP_ID"`
	GitHubAppClientID      string `env:"GITHUB_APP_CLIENT_ID"`
	GitHubAppClientSecret  string `env:"GITHUB_APP_CLIENT_SECRET"`
	GitHubAppPrivateKey    string `env:"GITHUB_APP_PRIVATE_KEY"`
	GitHubAppWebhookSecret string `env:"GITHUB_APP_WEBHOOK_SECRET"`
	GitHubAppSlug          string `env:"GITHUB_APP_SLUG"`
	GitHubSyncCallbackURL  string `env:"GITHUB_SYNC_CALLBACK_URL"`
	GitHubSyncPollInterval string `env:"GITHUB_SYNC_POLL_INTERVAL" envDefault:"15m"`
	// GITHUB_SYNC_PUSH_TIMEOUT is what one push may take before its size is
	// counted: a second is added for every MiB the repository holds.
	GitHubSyncPushTimeout string `env:"GITHUB_SYNC_PUSH_TIMEOUT" envDefault:"60s"`
	GitHubSyncMaxRepoMB   int    `env:"GITHUB_SYNC_MAX_REPO_MB" envDefault:"200"`
	GitHubSyncMaxFiles    int    `env:"GITHUB_SYNC_MAX_FILES" envDefault:"5000"`
	GitHubAPIBaseURL      string `env:"GITHUB_API_BASE_URL" envDefault:"https://api.github.com"`
	GitHubGitBaseURL      string `env:"GITHUB_GIT_BASE_URL" envDefault:"https://github.com"`
	// DriveBackupEnabled is Go only: backup to the user's Google Drive, dark by
	// default. Read with strings.EqualFold(v, "true"). No River client
	// (internal/riverx) may start while it is off.
	DriveBackupEnabled string `env:"DRIVE_BACKUP_ENABLED" envDefault:"false"`
	// VaultPropertiesEnabled indexes Markdown frontmatter into
	// vault_files.properties and turns on the properties API (backlog E8.2).
	VaultPropertiesEnabled string `env:"VAULT_PROPERTIES_ENABLED" envDefault:"false"`

	// Product analytics (posthog package). Off unless both are set, as in Swift.
	PostHogProjectToken string `env:"POSTHOG_PROJECT_TOKEN"`
	PostHogHost         string `env:"POSTHOG_HOST"`

	// LVGoJobs lists the background jobs this Go process runs. It is set only
	// on api-go-* (extraEnv), so a Swift job flag inherited from api-* never
	// starts a Go job by accident. See the roadmap's background job rule. Names are
	// the Swift type names, and internal/jobs fails boot on one it doesn't know.
	// "*" runs every job this process registers: registration mirrors Swift's own
	// start conditions, so it is the set Swift ran, for when Swift is at 0 replicas.
	LVGoJobs []string `env:"LV_GO_JOBS" envSeparator:","`
}

// Load reads Config from the process environment.
func Load() (Config, error) {
	return LoadFrom(nil)
}

// LoadFrom reads Config from environ (KEY=VALUE pairs). A nil environ reads the
// process environment.
func LoadFrom(environ map[string]string) (Config, error) {
	opts := env.Options{}
	if environ != nil {
		opts.Environment = environ
	}
	cfg, err := env.ParseAsWithOptions[Config](opts)
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	if !isSet(environ, "SELF_IMPROVEMENT_ECONOMY_MODEL") {
		cfg.SelfImprovementEconomyModel = cfg.UsageDegradeModel
	}
	cfg.CORSAllowedOrigins = cleanCSV(cfg.CORSAllowedOrigins)
	cfg.LVGoJobs = cleanCSV(cfg.LVGoJobs)
	return cfg, nil
}

// isSet tells unset from set but empty, which an envDefault can't: env applies the
// default to both, and a default taken from another key can't be written as a tag.
func isSet(environ map[string]string, key string) bool {
	if environ != nil {
		_, set := environ[key]
		return set
	}
	_, set := os.LookupEnv(key)
	return set
}

// cleanCSV trims every entry and drops empty ones, so "a, b,," is [a b].
func cleanCSV(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// BYOHermesRequireHTTPS is byoHermes.requireHttps: when unset, false in "dev"
// and true everywhere else, with LV_ENVIRONMENT itself defaulting to "dev". A
// set value is on only if it lowercases to "true".
func (c Config) BYOHermesRequireHTTPS() bool {
	if c.BYOHermesRequireHTTPSRaw == "" {
		return c.LVEnvironment != "" && c.LVEnvironment != "dev"
	}
	return strings.EqualFold(c.BYOHermesRequireHTTPSRaw, "true")
}

// AllJobs in LV_GO_JOBS turns on every registered job.
const AllJobs = "*"

// JobEnabled reports whether this process should run the named background job.
func (c Config) JobEnabled(name string) bool {
	for _, j := range c.LVGoJobs {
		if j == name || j == AllJobs {
			return true
		}
	}
	return false
}

// ColdStoragePath is billing.coldStoragePath: BILLING_COLD_STORAGE_PATH, or
// <VAULT_ROOT_PATH>/cold-storage.
func (c Config) ColdStoragePath() string {
	if c.BillingColdStoragePath != "" {
		return c.BillingColdStoragePath
	}
	return filepath.Join(c.VaultRootPath, "cold-storage")
}
