/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package config

const (
	// global
	globalPrefix = "global."
	imageSecret  = globalPrefix + "image_secret"
	domain       = globalPrefix + "domain"
	subDomain    = globalPrefix + "sub_domain"

	netPrefix = "net."
	rdmaName  = netPrefix + "rdma_name"
	ingress   = netPrefix + "ingress"

	// crypto
	cryptoPrefix     = "crypto."
	cryptoEnable     = cryptoPrefix + "enable"
	cryptoSecretPath = cryptoPrefix + "secret_path"

	// server
	serverPrefix = "server."
	serverPort   = serverPrefix + "port"
	// serverTrustedProxies lists the proxies (IP addresses or CIDRs) in front of the API server.
	serverTrustedProxies = serverPrefix + "trusted_proxies"

	// ssh
	sshPrefix     = "ssh."
	sshEnable     = sshPrefix + "enable"
	sshServerIP   = sshPrefix + "server_ip"
	sshServerPort = sshPrefix + "server_port"
	sshSecretPath = sshPrefix + "secret_path"

	// ssh remote port forwarding (`ssh -R`)
	sshReverseForwardPrefix        = sshPrefix + "reverse_forward."
	sshReverseForwardEnable        = sshReverseForwardPrefix + "enable"
	sshReverseForwardBindAddresses = sshReverseForwardPrefix + "bind_addresses"
	sshReverseForwardPortMin       = sshReverseForwardPrefix + "port_min"
	sshReverseForwardPortMax       = sshReverseForwardPrefix + "port_max"
	sshReverseForwardMaxPerSession = sshReverseForwardPrefix + "max_forwards_per_session"

	// health_check
	healthCheckPrefix = "health_check."
	healthCheckEnable = healthCheckPrefix + "enable"
	healthCheckPort   = healthCheckPrefix + "port"

	// metrics
	metricsPrefix = "metrics."
	metricsEnable = metricsPrefix + "enable"
	metricsPort   = metricsPrefix + "port"

	// leader_election
	leaderElectionPrefix = "leader_election."
	leaderElectionEnable = leaderElectionPrefix + "enable"

	// workspace
	workspacePrefix              = "workspace."
	memoryReservePercent         = workspacePrefix + "mem_reserve_percent"
	cpuReservePercent            = workspacePrefix + "cpu_reserve_percent"
	ephemeralStoreReservePercent = workspacePrefix + "ephemeral_store_reserve_percent"

	// workload
	workloadPrefix = "workload."
	// The maximum percentage of total local storage that a single task can allocate
	// No configuration or a value of 0 indicates no limit.
	maxEphemeralStorePercent  = workloadPrefix + "max_ephemeral_store_percent"
	workloadHangCheckInterval = workloadPrefix + "hang_check_interval"
	workloadTTLSecond         = workloadPrefix + "ttl_second"
	// How often each cluster's workloads are reconciled against Robust's sync digest,
	// and for how long an ended workload kept only in the database is still synced.
	workloadRobustSyncInterval  = workloadPrefix + "robust_sync_interval_second"
	workloadRobustSyncRetention = workloadPrefix + "robust_sync_retention_day"
	workloadRobustNodeSync      = workloadPrefix + "robust_node_sync_enable"
	workloadLowUtilEnable       = workloadPrefix + "low_utilization_enable"
	workloadDindImage           = workloadPrefix + "dind_image"
	// How often workspace usage is sampled, and for how many days the samples
	// and their hourly rollups are kept.
	workloadUsageSampleInterval  = workloadPrefix + "usage_sample_interval_second"
	workloadUsageSampleRetention = workloadPrefix + "usage_sample_retention_day"
	workloadUsageHourlyRetention = workloadPrefix + "usage_hourly_retention_day"

	// opensearch
	openSearchPrefix      = "opensearch."
	openSearchEnable      = openSearchPrefix + "enable"
	openSearchSecretPath  = openSearchPrefix + "secret_path"
	openSearchEndpoint    = openSearchPrefix + "endpoint"
	openSearchUser        = "username"
	openSearchPassword    = "password"
	openSearchIndexPrefix = openSearchPrefix + "prefix"

	// post training
	postTrainingEnable = "post_training.enable"

	// db
	dbPrefix               = "db."
	dbEnable               = dbPrefix + "enable"
	dbSecretPath           = dbPrefix + "secret_path"
	dbSslMode              = dbPrefix + "ssl_mode"
	dbTargetSessionAttrs   = dbPrefix + "target_session_attrs"
	dbMaxOpenConns         = dbPrefix + "max_open_conns"
	dbMaxIdleConns         = dbPrefix + "max_idle_conns"
	dbMaxLifetime          = dbPrefix + "max_life_time_second"
	dbMaxIdleTimeSecond    = dbPrefix + "max_idle_time_second"
	dbConnectTimeoutSecond = dbPrefix + "connect_timeout_second"
	dbRequestTimeoutSecond = dbPrefix + "request_timeout_second"

	// ops_job
	opsJobPrefix        = "ops_job."
	opsJobTTLSecond     = opsJobPrefix + "ttl_second"
	opsJobTimeoutSecond = opsJobPrefix + "timeout_second"
	opsJobDownloadImage = opsJobPrefix + "download_image"
	opsJobEvalImage     = opsJobPrefix + "evalscope_image"

	// prewarm
	prewarmPrefix           = opsJobPrefix + "prewarm."
	prewarmTimeoutSecond    = prewarmPrefix + "timeout_second"
	prewarmWorkerConcurrent = prewarmPrefix + "worker_concurrent"

	modelPrewarmPrefix        = opsJobPrefix + "model_prewarm."
	modelPrewarmTimeoutSecond = modelPrewarmPrefix + "timeout_second"
	modelPrewarmImage         = modelPrewarmPrefix + "image"
	modelPrewarmMaxConcurrent = modelPrewarmPrefix + "max_concurrent"
	modelPrewarmPendingSecond = modelPrewarmPrefix + "pending_timeout_second"

	exportImageTimeoutSecond = opsJobPrefix + "export_image.timeout_second"

	// s3
	s3Prefix     = "s3."
	s3Enable     = s3Prefix + "enable"
	s3SecretPath = s3Prefix + "secret_path"
	s3ExpireDay  = s3Prefix + "expire_day"

	// addon
	addonPrefix  = "addon."
	addonDefault = addonPrefix + "default"

	// user
	userPrefix            = "user."
	userTokenExpireSecond = userPrefix + "token_expire"

	// users: what every user holds when an administrator has granted nothing
	usersPrefix                = "users."
	usersBaseRoles             = usersPrefix + "base_roles"
	usersJoinDefaultWorkspaces = usersPrefix + "join_default_workspaces"

	// console: what the web console shows
	consolePrefix        = "console."
	consoleAccessContact = consolePrefix + "access_contact"
	// consoleReturnPrefixes lists the path prefixes on the console's own host that the console
	// returns to with a full-page navigation after sign-in (/login?redirect=<path>).
	consoleReturnPrefixes = consolePrefix + "return_prefixes"

	// identity: the identity service the teams come from
	identityPrefix     = "identity."
	identityConsoleURL = identityPrefix + "console_url"

	// workspace_access: the requests for direct access to a workspace
	workspaceAccessPrefix     = "workspace_access."
	workspaceAccessPendingTTL = workspaceAccessPrefix + "pending_ttl"

	// tls (outbound HTTPS verification for third-party / model endpoints)
	tlsPrefix         = "tls."
	tlsVerifyOutbound = tlsPrefix + "verify_outbound"

	// notification
	notificationPrefix     = "notification."
	notificationEnable     = notificationPrefix + "enable"
	notificationSecretPath = notificationPrefix + "secret_path"
	// notificationAlertWorkloadRecipients sends a workload's alerts by e-mail to its owner and the managers of its
	// workspace, besides the channels.
	notificationAlertWorkloadRecipients = notificationPrefix + "alert_workload_recipients"
	// notificationFaults sends the notifications of the faults, to the channels of their rules and to the owners of the
	// workloads.
	notificationFaults = notificationPrefix + "faults"
	// notificationPlatformNoticeDefault is whether a user who has not chosen is told of the trouble the platform has with
	// the user's workloads.
	notificationPlatformNoticeDefault = notificationPrefix + "platform_notice_default"
	// notificationAlertGroupWaitSecond is how long the alerts of one rule are gathered into one notification per
	// destination; 0 sends each alert on its own.
	notificationAlertGroupWaitSecond = notificationPrefix + "alert_group_wait_second"

	// email relay
	emailRelaySubmitTokenFile = "email_relay.submit_token_file"

	// sso
	ssoPrefix     = "sso."
	ssoEnable     = ssoPrefix + "enable"
	ssoSecretPath = ssoPrefix + "secret_path"
	// ssoBridgeAllowlist lists the web origins (optionally with a path prefix) that may receive an SSO authorization code.
	ssoBridgeAllowlist = ssoPrefix + "bridge_allowlist"
	// sso.login: the console signs in at an OpenID Connect provider as a public client with PKCE
	// (authorization code flow), instead of at the provider of sso.secret_path. Off by default.
	ssoLoginPrefix      = ssoPrefix + "login."
	ssoLoginEnable      = ssoLoginPrefix + "enable"
	ssoLoginIssuer      = ssoLoginPrefix + "issuer"
	ssoLoginClientId    = ssoLoginPrefix + "client_id"
	ssoLoginRedirectURI = ssoLoginPrefix + "redirect_uri"

	// cicd
	cicdPrefix                  = "cicd."
	cicdEnable                  = cicdPrefix + "enable"
	cicdRoleName                = cicdPrefix + "role_name"
	cicdControllerName          = cicdPrefix + "controller_name"
	cicdNoProxy                 = cicdPrefix + "no_proxy"
	cicdProxyRelayPort          = cicdPrefix + "proxy_relay_port"
	cicdFailureEnrichTimeoutSec = cicdPrefix + "failure_enrich_timeout_seconds"
	// model
	modelPrefix          = "model."
	modelDownloaderImage = modelPrefix + "downloader_image"
	modelCleanupImage    = modelPrefix + "cleanup_image"
	modelMaxDownloads    = modelPrefix + "max_concurrent_downloads"
	modelDownloadTimeout = modelPrefix + "download_timeout_second"

	// proxy
	proxyPrefix = "proxy."
	proxyList   = proxyPrefix + "services"

	// cd
	cdPrefix          = "cd."
	cdRequireApproval = cdPrefix + "require_approval"
	// Deployable components for CD
	cdComponents = cdPrefix + "components"
	cdJobImage   = cdPrefix + "job_image"

	// torchft
	torchftPrefix     = "torchft."
	torchFTLightHouse = torchftPrefix + "lighthouse"

	// tracing
	tracingPrefix        = "tracing."
	tracingEnable        = tracingPrefix + "enable"
	tracingMode          = tracingPrefix + "mode"
	tracingSamplingRatio = tracingPrefix + "sampling_ratio"
	tracingOtlpEndpoint  = tracingPrefix + "otlp_endpoint"

	// robust: credentials SaFE presents to the Robust API (robust-api module of
	// robust-manager / robust-analyzer) on the data clusters.
	robustPrefix             = "robust."
	robustSecretPath         = robustPrefix + "secret_path"
	robustServiceTokenSecret = robustPrefix + "service_token_secret"
	robustManagementCluster  = robustPrefix + "management_cluster"

	// langfuse_proxy
	langfuseProxyPrefix     = "langfuse_proxy."
	langfuseProxySecretPath = langfuseProxyPrefix + "secret_path"

	// pluggable authentication
	authPrefix          = "auth."
	authMode            = authPrefix + "mode"
	authAuthenticators  = authPrefix + "authenticators"
	authGroupMappings   = authPrefix + "group_mappings"
	authLoginURL        = authPrefix + "login_url"
	authLogoutURL       = authPrefix + "logout_url"
	authKeyActors       = authPrefix + "key_actors"
	authAPIKeysURL      = authPrefix + "api_keys_url"
	authSCIMEnabled     = authPrefix + "scim.enabled"
	authSCIMIdentityURL = authPrefix + "scim.identity_url"
	authSCIMPublicURL   = authPrefix + "scim.public_url"
	authSCIMTokenSecret = authPrefix + "scim.token_secret"
	authAllowOIDCOnly   = authPrefix + "allow_oidc_only"
	authConnection      = authPrefix + "connection"
	authAccountsURL     = authPrefix + "accounts_url"
	authKeysConsoleURL  = authPrefix + "keys_console_url"

	// reads of the data planes through the apiserver
	dataplaneDebugAgentUsers = "dataplane.debug_agent.users"
	dataplaneDebugAgentRate  = "dataplane.debug_agent.rate"
	dataplaneDebugAgentBurst = "dataplane.debug_agent.burst"

	// client ids trusted to run read-only commands on nodes for the operations agent
	opsAgentClientIds = "ops_agent.client_ids"
	// client ids that pass a request of the operations agent on, with a token exchanged from its own
	opsAgentViaClientIds = "ops_agent.via_client_ids"

	// rbac projection of workspace membership
	rbacPrefix        = "rbac."
	rbacSubjectPrefix = rbacPrefix + "subject_prefix"

	// llm_gateway
	llmGatewayPrefix     = "llm_gateway."
	llmGatewayEnable     = llmGatewayPrefix + "enabled"
	llmGatewaySecretPath = llmGatewayPrefix + "secret_path"

	// monarch
	monarchPrefix     = "monarch."
	monarchEnable     = monarchPrefix + "enable"
	monarchClientRole = monarchPrefix + "client_role"

	// sandbox
	sandboxPrefix            = "sandbox."
	sandboxEnable            = sandboxPrefix + "enable"
	sandboxNamespace         = sandboxPrefix + "namespace"
	sandboxSecret            = sandboxPrefix + "secret"
	sandboxEnvdInjectorImage = sandboxPrefix + "envd_injector_image"

	// sandbox identity admission (webhooks)
	sandboxAdmissionPrefix     = sandboxPrefix + "admission."
	sandboxAdmissionEnabled    = sandboxAdmissionPrefix + "enabled"
	sandboxAdmissionCreator    = sandboxAdmissionPrefix + "creator"
	sandboxAdmissionJWKS       = sandboxAdmissionPrefix + "jwks"
	sandboxAdmissionJWKSURL    = sandboxAdmissionPrefix + "jwks_url"
	sandboxAdmissionIssuer     = sandboxAdmissionPrefix + "issuer"
	sandboxAdmissionAudience   = sandboxAdmissionPrefix + "audience"
	sandboxAdmissionTokenType  = sandboxAdmissionPrefix + "token_type"
	sandboxAdmissionAlgorithm  = sandboxAdmissionPrefix + "algorithm"
	sandboxAdmissionActor      = sandboxAdmissionPrefix + "actor"
	sandboxAdmissionDetailType = sandboxAdmissionPrefix + "detail_type"
	sandboxAdmissionAnnotation = sandboxAdmissionPrefix + "annotation"
	sandboxAdmissionKind       = sandboxAdmissionPrefix + "kind"
	sandboxAdmissionCAFile     = sandboxAdmissionPrefix + "ca_file"

	// mcp
	mcpPrefix         = "mcp."
	mcpEnable         = mcpPrefix + "enabled"
	mcpBasePath       = mcpPrefix + "base_path"
	mcpInstructions   = mcpPrefix + "instructions"
	mcpAllowedOrigins = mcpPrefix + "allowed_origins"

	// external_execution
	externalExecutionPrefix            = "external_execution."
	externalExecutionEnabled           = externalExecutionPrefix + "enabled"
	externalExecutionObservationMaxAge = externalExecutionPrefix + "observation_max_age_seconds"
	externalExecutionWorkspaceResync   = externalExecutionPrefix + "workspace_resync_seconds"
	externalExecutionUserDirMounts     = externalExecutionPrefix + "user_dir_mounts"

	// model_optimization (hyperloom via primus-claw)
	modelOptimizationPrefix       = "model_optimization."
	modelOptimizationEnable       = modelOptimizationPrefix + "enabled"
	modelOptimizationClawBaseURL  = modelOptimizationPrefix + "claw_base_url"
	modelOptimizationClawAgentID  = modelOptimizationPrefix + "claw_agent_id"
	modelOptimizationSecretPath   = modelOptimizationPrefix + "secret_path"
	modelOptimizationDefaultWS    = modelOptimizationPrefix + "default_workspace"
	modelOptimizationConcurrency  = modelOptimizationPrefix + "max_concurrent"
	modelOptimizationClawPluginID = modelOptimizationPrefix + "claw_plugin_id"

	// save_image: where a saved workload image is staged and published, per cluster
	saveImageClusters = "save_image.clusters"
)
