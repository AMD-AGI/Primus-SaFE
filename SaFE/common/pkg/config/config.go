/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
)

// ProxyService represents a proxy service configuration
type ProxyService struct {
	Name       string `json:"name" yaml:"name" mapstructure:"name"`                      // Service name
	Prefix     string `json:"prefix" yaml:"prefix" mapstructure:"prefix"`                // URL prefix for the proxy route
	Target     string `json:"target" yaml:"target" mapstructure:"target"`                // Target service URL
	Enabled    bool   `json:"enabled" yaml:"enabled" mapstructure:"enabled"`             // Whether the proxy is enabled
	AuthHeader string `json:"auth_header" yaml:"auth_header" mapstructure:"auth_header"` // Optional: replace Authorization with Basic auth (format: "user:pass")
}

// SetValue sets a configuration value for the specified key.
func SetValue(key, value string) {
	viper.Set(key, value)
}

// UnsetValue removes a value set with SetValue, so that the key reads as not configured again (which
// is not the same as configured empty).
func UnsetValue(key string) {
	viper.Set(key, nil)
}

// LoadConfig loads configuration from the specified file path.
func LoadConfig(path string) error {
	viper.SetConfigFile(path)
	viper.SetConfigType("yaml")
	return viper.ReadInConfig()
}

func getString(key, defaultValue string) string {
	if !viper.IsSet(key) {
		return defaultValue
	}
	return viper.GetString(key)
}

func getBool(key string, defaultValue bool) bool {
	if !viper.IsSet(key) {
		return defaultValue
	}
	return viper.GetBool(key)
}

func getInt(key string, defaultValue int) int {
	if !viper.IsSet(key) {
		return defaultValue
	}
	return viper.GetInt(key)
}

func getFloat(key string, defaultValue float64) float64 {
	if !viper.IsSet(key) {
		return defaultValue
	}
	return viper.GetFloat64(key)
}

// getStringSlice reads a YAML list, falling back to a comma separated scalar so
// both `["a", "b"]` and `"a,b"` are accepted.
func getStringSlice(key string, defaultValue []string) []string {
	if !viper.IsSet(key) {
		return defaultValue
	}
	// viper splits a scalar on whitespace, which would keep the commas; decide on
	// the raw value first, rather than doing the list work and throwing it away -
	// this is re-read for every SSH connection.
	if _, isScalar := viper.Get(key).(string); isScalar {
		return getStrings(key)
	}
	values := removeBlank(viper.GetStringSlice(key))
	// An empty result here means the key was set to an empty list, which is not the
	// same as leaving it out: the operator removed every entry, and answering with
	// the default would hand back a value they deleted.
	return values
}

func getStrings(key string) []string {
	val := viper.GetString(key)
	return removeBlank(strings.Split(val, ","))
}

func removeBlank(slice []string) []string {
	var result []string
	for _, val := range slice {
		if trim := strings.TrimSpace(val); trim != "" {
			result = append(result, trim)
		}
	}
	return result
}

// IsCryptoEnable returns whether encryption is enabled.
func IsCryptoEnable() bool {
	return getBool(cryptoEnable, true)
}

// GetCryptoKey returns the encryption key.
func GetCryptoKey() string {
	return getFromFile(cryptoSecretPath, "key")
}

// IsHealthCheckEnabled returns whether health checks are enabled.
func IsHealthCheckEnabled() bool {
	return getBool(healthCheckEnable, true)
}

// GetHealthCheckPort returns the port for health check endpoint.
func GetHealthCheckPort() int {
	return getInt(healthCheckPort, 0)
}

// IsMetricsEnabled returns whether the Prometheus metrics endpoint is enabled.
func IsMetricsEnabled() bool {
	return getBool(metricsEnable, false)
}

// GetMetricsPort returns the port for the Prometheus metrics endpoint.
func GetMetricsPort() int {
	return getInt(metricsPort, 0)
}

// IsLeaderElectionEnable returns whether leader election is enabled.
func IsLeaderElectionEnable() bool {
	return getBool(leaderElectionEnable, true)
}

// GetServerPort returns the API server port.
func GetServerPort() int {
	return getInt(serverPort, 0)
}

// GetTrustedProxies returns the proxies (IP addresses or CIDRs) whose X-Forwarded-For and
// X-Real-IP headers name the client address. Empty means no proxy is trusted. The value is a
// list or a comma separated string; a blank entry is returned as an empty string.
func GetTrustedProxies() []string {
	if !viper.IsSet(serverTrustedProxies) {
		return nil
	}
	var entries []string
	if scalar, isScalar := viper.Get(serverTrustedProxies).(string); isScalar {
		if strings.TrimSpace(scalar) == "" {
			return nil
		}
		entries = strings.Split(scalar, ",")
	} else {
		entries = viper.GetStringSlice(serverTrustedProxies)
	}
	proxies := make([]string, 0, len(entries))
	for _, entry := range entries {
		proxies = append(proxies, strings.TrimSpace(entry))
	}
	return proxies
}

// IsSSHEnable returns whether SSH access is enabled.
func IsSSHEnable() bool {
	return getBool(sshEnable, false)
}

// GetSSHServerIP returns the SSH server IP address.
func GetSSHServerIP() string {
	return getString(sshServerIP, "")
}

// GetSSHServerPort returns the SSH server port.
func GetSSHServerPort() int {
	return getInt(sshServerPort, 0)
}

// GetSSHRsaPublic returns the SSH RSA public key path.
func GetSSHRsaPublic() string {
	return getFromFile(sshSecretPath, "id_rsa.pub")
}

// GetSSHRsaPrivate returns the SSH RSA private key path.
func GetSSHRsaPrivate() string {
	return getFromFile(sshSecretPath, "id_rsa")
}

// IsSSHReverseForwardEnable returns whether SSH remote port forwarding (`ssh -R`)
// is enabled. On by default: it is what an SSH client already expects of a dev box,
// and what bounds it is the rest of the policy - loopback only, a port range, and a
// per-session limit - not the absence of the feature. A deployment that does not
// want pod traffic leaving through a developer's network turns it off here.
func IsSSHReverseForwardEnable() bool {
	return getBool(sshReverseForwardEnable, true)
}

// GetSSHReverseForwardBindAddresses returns the addresses a remote forward may
// listen on inside the target Pod.
func GetSSHReverseForwardBindAddresses() []string {
	return getStringSlice(sshReverseForwardBindAddresses, []string{"127.0.0.1"})
}

// GetSSHReverseForwardPortMin returns the lowest port a remote forward may bind.
// The default is the first unprivileged port: a forward that could take 22, 53 or
// 443 would shadow the pod's own services, while everything above that is the
// user's own business, as it would be on a dev box.
func GetSSHReverseForwardPortMin() int {
	return getInt(sshReverseForwardPortMin, 1024)
}

// GetSSHReverseForwardPortMax returns the highest port a remote forward may bind.
func GetSSHReverseForwardPortMax() int {
	return getInt(sshReverseForwardPortMax, 65535)
}

// GetSSHReverseForwardMaxPerSession returns how many remote forwards a single SSH
// session may hold at once.
func GetSSHReverseForwardMaxPerSession() int {
	return getInt(sshReverseForwardMaxPerSession, 8)
}

// GetMemoryReservePercent returns the percentage of memory to reserve.
func GetMemoryReservePercent() float64 {
	return getFloat(memoryReservePercent, 0)
}

// GetCpuReservePercent returns the percentage of CPU to reserve.
func GetCpuReservePercent() float64 {
	return getFloat(cpuReservePercent, 0)
}

// GetEphemeralStoreReservePercent returns the percentage of ephemeral storage to reserve.
func GetEphemeralStoreReservePercent() float64 {
	return getFloat(ephemeralStoreReservePercent, 0)
}

// GetMaxEphemeralStorePercent returns the maximum percentage of ephemeral storage allowed.
func GetMaxEphemeralStorePercent() float64 {
	return getFloat(maxEphemeralStorePercent, 0)
}

// GetWorkloadHangCheckInterval returns the interval for checking hung workloads.
func GetWorkloadHangCheckInterval() int {
	return getInt(workloadHangCheckInterval, 0)
}

// GetWorkloadTTLSecond returns the TTL in seconds for completed workloads.
func GetWorkloadTTLSecond() int {
	return getInt(workloadTTLSecond, 60)
}

// GetWorkloadRobustSyncIntervalSecond returns how often, in seconds, each cluster's
// workloads are reconciled against Robust.
func GetWorkloadRobustSyncIntervalSecond() int {
	return getInt(workloadRobustSyncInterval, 60)
}

// GetWorkloadRobustSyncRetentionDay returns for how many days after its end a
// workload kept only in the database is still synced to Robust.
func GetWorkloadRobustSyncRetentionDay() int {
	return getInt(workloadRobustSyncRetention, 7)
}

// IsWorkloadRobustNodeSyncEnable reports whether resource-manager syncs the
// nodes SaFE manages to Robust, on the workload sync's reconcile interval.
func IsWorkloadRobustNodeSyncEnable() bool {
	return getBool(workloadRobustNodeSync, true)
}

// IsWorkloadLowUtilizationEnable reports whether job-manager stops running
// workloads under their workspace's low GPU utilization policy.
func IsWorkloadLowUtilizationEnable() bool {
	return getBool(workloadLowUtilEnable, false)
}

// GetWorkloadUsageSampleIntervalSecond returns how often, in seconds,
// resource-manager samples each workspace's resource usage.
func GetWorkloadUsageSampleIntervalSecond() int {
	return getInt(workloadUsageSampleInterval, 300)
}

// GetWorkloadUsageSampleRetentionDay returns for how many days the workspace usage samples are kept.
func GetWorkloadUsageSampleRetentionDay() int {
	return getInt(workloadUsageSampleRetention, 14)
}

// GetWorkloadUsageHourlyRetentionDay returns for how many days the hourly workspace usage rollups are kept.
func GetWorkloadUsageHourlyRetentionDay() int {
	return getInt(workloadUsageHourlyRetention, 400)
}

// IsOpenSearchEnable returns whether OpenSearch is enabled.
func IsOpenSearchEnable() bool {
	return getBool(openSearchEnable, false)
}

// GetOpenSearchEndpoint returns the OpenSearch endpoint URL.
func GetOpenSearchEndpoint() string {
	return getString(openSearchEndpoint, "")
}

// GetOpenSearchUser returns the OpenSearch username.
func GetOpenSearchUser() string {
	if user := getString(openSearchPrefix+openSearchUser, ""); len(user) > 0 {
		return user
	}
	return getFromFile(openSearchSecretPath, openSearchUser)
}

// GetOpenSearchPasswd returns the OpenSearch password.
func GetOpenSearchPasswd() string {
	if passwd := getString(openSearchPrefix+openSearchPassword, ""); len(passwd) > 0 {
		return passwd
	}
	return getFromFile(openSearchSecretPath, openSearchPassword)
}

// GetOpenSearchIndexPrefix returns the prefix for OpenSearch indices.
func GetOpenSearchIndexPrefix() string {
	return getString(openSearchIndexPrefix, "")
}

// IsPostTrainingEnable returns whether Post Training is enabled. The chart sets it only when the database is
// enabled too; code that uses the database still checks IsDBEnable.
func IsPostTrainingEnable() bool {
	return getBool(postTrainingEnable, false)
}

// IsDBEnable returns whether the database is enabled.
func IsDBEnable() bool {
	return getBool(dbEnable, false)
}

// GetDBHost returns the database host address.
func GetDBHost() string {
	return getFromFile(dbSecretPath, "host")
}

// GetDBPort returns the database port number.
func GetDBPort() int {
	data := getFromFile(dbSecretPath, "port")
	n, err := strconv.Atoi(data)
	if err != nil {
		return 0
	}
	return n
}

// GetDBName returns the database name.
func GetDBName() string {
	return getFromFile(dbSecretPath, "dbname")
}

// GetDBUser returns the database username.
func GetDBUser() string {
	return getFromFile(dbSecretPath, "user")
}

// GetDBPassword returns the database password.
func GetDBPassword() string {
	return getFromFile(dbSecretPath, "password")
}

// GetDBSslMode returns the database SSL mode.
func GetDBSslMode() string {
	return getString(dbSslMode, "require")
}

// GetDBTargetSessionAttrs returns the session the driver must be given, or an
// empty string to accept whichever it reaches.
//
// `read-write` makes the driver ask, at connect time, whether the session it
// just opened can write, and refuse it when it cannot. Without that a connection
// to a demoted replica is accepted and fails only later, on the first write, with
// SQLSTATE 25006 -- and every component here writes, so a read-only session is
// never one it can use.
//
// Configurable because it constrains what the address in the DB secret is allowed
// to resolve to: a deployment that deliberately points at a replica has to clear
// this, or every connection fails outright rather than serving reads.
func GetDBTargetSessionAttrs() string {
	return getString(dbTargetSessionAttrs, "read-write")
}

// GetDBMaxOpenConns returns the maximum number of open database connections.
func GetDBMaxOpenConns() int {
	return getInt(dbMaxOpenConns, 100)
}

// GetDBMaxIdleConns returns the maximum number of idle database connections.
func GetDBMaxIdleConns() int {
	return getInt(dbMaxIdleConns, 10)
}

// GetDBMaxLifetimeSecond returns the maximum lifetime of database connections in seconds.
func GetDBMaxLifetimeSecond() int {
	return getInt(dbMaxLifetime, 600)
}

// GetDBMaxIdleTimeSecond returns the maximum idle time of database connections in seconds.
func GetDBMaxIdleTimeSecond() int {
	return getInt(dbMaxIdleTimeSecond, 60)
}

// GetDBConnectTimeoutSecond returns the database connection timeout in seconds.
func GetDBConnectTimeoutSecond() int {
	return getInt(dbConnectTimeoutSecond, 10)
}

// GetDBRequestTimeoutSecond returns the database request timeout in seconds.
func GetDBRequestTimeoutSecond() int {
	return getInt(dbRequestTimeoutSecond, 20)
}

// GetOpsJobTTLSecond returns the TTL in seconds for operations jobs.
func GetOpsJobTTLSecond() int {
	return getInt(opsJobTTLSecond, 60)
}

// GetOpsJobTimeoutSecond returns the timeout in seconds for operations jobs.
func GetOpsJobTimeoutSecond() int {
	return getInt(opsJobTimeoutSecond, 0)
}

// GetDownloadJoImage returns the image name for downloading jobs.
func GetDownloadJoImage() string {
	return getString(opsJobDownloadImage, "docker.io/primussafe/s3-downloader:latest")
}

// GetEvalScopeImage returns the image name for evaluation jobs.
func GetEvalScopeImage() string {
	return getString(opsJobEvalImage, "docker.io/primussafe/evalscope:latest")
}

// GetPrewarmTimeoutSecond returns the timeout in seconds for prewarm jobs.
func GetPrewarmTimeoutSecond() int {
	return getInt(prewarmTimeoutSecond, 900)
}

// GetPrewarmWorkerConcurrent returns the number of concurrent workers for prewarm jobs.
func GetPrewarmWorkerConcurrent() int {
	return getInt(prewarmWorkerConcurrent, 10)
}

// GetExportImageTimeoutSecond returns the default timeout in seconds for saving a workload
// as an image: an export is designed to take up to 12 hours (a layer of up to 500 GiB), far
// longer than other ops jobs.
func GetExportImageTimeoutSecond() int {
	return getInt(exportImageTimeoutSecond, 43200)
}

// GetModelPrewarmImage returns the image of the pod that prewarms a model on a node without node-agent.
// The image must provide bash, find, xargs, stat and awk.
func GetModelPrewarmImage() string {
	return getString(modelPrewarmImage, "docker.io/primussafe/model-prewarm:latest")
}

// GetModelPrewarmMaxConcurrent returns how many nodes of one model prewarm job may be prewarmed
// by pods at the same time: 4 when unset; 0 or a negative value means no limit.
func GetModelPrewarmMaxConcurrent() int {
	return getInt(modelPrewarmMaxConcurrent, 4)
}

// GetModelPrewarmPendingTimeoutSecond returns how long a prewarm pod may stay unscheduled
// before its node is reported as failed: 0 when unset or not positive, meaning no pending timeout.
func GetModelPrewarmPendingTimeoutSecond() int {
	return getInt(modelPrewarmPendingSecond, 0)
}

// GetModelPrewarmTimeoutSecond returns the timeout in seconds for model prewarm jobs.
func GetModelPrewarmTimeoutSecond() int {
	return getInt(modelPrewarmTimeoutSecond, 7200)
}

// IsS3Enable returns whether S3 storage is enabled.
func IsS3Enable() bool {
	return getBool(s3Enable, false)
}

// GetS3AccessKey returns the S3 access key.
func GetS3AccessKey() string {
	return getFromFile(s3SecretPath, "access_key")
}

// GetS3SecretKey returns the S3 secret key.
func GetS3SecretKey() string {
	return getFromFile(s3SecretPath, "secret_key")
}

// GetS3Bucket returns the S3 bucket name.
func GetS3Bucket() string {
	return getFromFile(s3SecretPath, "bucket")
}

// GetS3Endpoint returns the S3 endpoint URL.
func GetS3Endpoint() string {
	return getFromFile(s3SecretPath, "endpoint")
}

// GetS3CABundle returns the PEM certificates of the authorities that sign the S3 endpoint's certificate, from the
// optional ca_bundle item of the S3 secret. They are trusted in addition to the system's authorities, for an
// endpoint behind a private authority.
func GetS3CABundle() string {
	return getFromFile(s3SecretPath, "ca_bundle")
}

// IsS3InsecureSkipVerify reports whether the S3 secret turns the verification of the endpoint's certificate off,
// with its optional insecure_skip_verify item set to true. It is meant for an endpoint whose certificate cannot be
// verified at all; one signed by a private authority is verified with ca_bundle.
func IsS3InsecureSkipVerify() bool {
	return strings.EqualFold(getFromFile(s3SecretPath, "insecure_skip_verify"), "true")
}

// GetS3ExpireDay returns the number of days after which S3 objects expire.
func GetS3ExpireDay() int32 {
	resp := getInt(s3ExpireDay, 0)
	return int32(resp)
}

func getFromFile(configPath, item string) string {
	path := getString(configPath, "")
	data, err := os.ReadFile(filepath.Join(path, item))
	if err != nil {
		return ""
	}
	key := string(data)
	return strings.TrimRight(key, "\r\n")
}

// GetRdmaName returns the RDMA resource name.
func GetRdmaName() string {
	return getString(rdmaName, "")
}

// GetAddons returns the list of enabled addons.
func GetAddons(version *string) []string {
	name := addonPrefix
	if version != nil {
		name = fmt.Sprintf("%s-%s", name, *version)
	}
	addons := getStrings(name)
	if len(addons) > 0 {
		return addons
	}
	return getStrings(addonDefault)
}

// GetImageSecret returns the default image pull secret name.
func GetImageSecret() string {
	return getString(imageSecret, "")
}

// GetUserTokenExpire returns the user token expiration time in seconds.
func GetUserTokenExpire() int {
	return getInt(userTokenExpireSecond, -1)
}

// GetUserBaseRoles returns users.base_roles as configured: the roles every user who is not a
// system administrator holds. It is nil when the key is not set. Callers that need the
// effective list (defaulted and sanitized) use commonuser.BaseRoles.
func GetUserBaseRoles() []string {
	return getStringSlice(usersBaseRoles, nil)
}

// IsUserJoinDefaultWorkspaces reports whether every user is added to the workspaces marked as
// default: when the user is created or updated, and when a workspace is marked as default
// (users.join_default_workspaces, true unless set).
func IsUserJoinDefaultWorkspaces() bool {
	return getBool(usersJoinDefaultWorkspaces, true)
}

// GetConsoleAccessContact returns console.access_contact, the line the web console's
// "no access yet" page shows to a user who holds no access. It is empty unless set.
func GetConsoleAccessContact() string {
	return strings.TrimSpace(getString(consoleAccessContact, ""))
}

// DefaultIdentityConsoleURL is the identity console on the console host, used in external mode when
// identity.console_url is unset or blank.
const DefaultIdentityConsoleURL = "/identity"

// GetIdentityConsoleURL returns identity.console_url without a trailing slash: the address of the identity
// console, from which links to team pages are built. Only a path or an http(s) URL counts. Unset or blank:
// DefaultIdentityConsoleURL in external mode, empty otherwise.
func GetIdentityConsoleURL() string {
	def := ""
	if GetAuthMode() == AuthModeExternal {
		def = DefaultIdentityConsoleURL
	}
	return strings.TrimRight(consoleURL(stringOr(identityConsoleURL, def)), "/")
}

// DefaultWorkspaceAccessPendingTTL is how long a workspace access request stays pending before it is closed.
const DefaultWorkspaceAccessPendingTTL = 336 * time.Hour

// GetWorkspaceAccessPendingTTL returns workspace_access.pending_ttl, a Go duration. A missing value is
// DefaultWorkspaceAccessPendingTTL; an invalid or non-positive one is DefaultWorkspaceAccessPendingTTL
// together with an error that names the value.
func GetWorkspaceAccessPendingTTL() (time.Duration, error) {
	raw := strings.TrimSpace(getString(workspaceAccessPendingTTL, ""))
	if raw == "" {
		return DefaultWorkspaceAccessPendingTTL, nil
	}
	ttl, err := time.ParseDuration(raw)
	if err != nil || ttl <= 0 {
		return DefaultWorkspaceAccessPendingTTL, fmt.Errorf("%s %q is not a positive Go duration, using %s",
			workspaceAccessPendingTTL, raw, DefaultWorkspaceAccessPendingTTL)
	}
	return ttl, nil
}

// GetConsoleOrigin returns the external address of the console, https://<sub_domain>.<domain>, or ""
// when either part is unset.
func GetConsoleOrigin() string {
	return clusterOrigin()
}

// DefaultConsoleReturnPrefixes are the web apps on the console's host that a sign-in returns to
// when console.return_prefixes is not set.
var DefaultConsoleReturnPrefixes = []string{"/dispatron", "/autopilot", "/binding", "/blog-drafts", "/identity"}

// consoleReturnPrefixRE is one or more plain path segments, none starting with a dot (so no "."
// or ".." segment) and no trailing slash: "/dispatron", "/apps/blog".
var consoleReturnPrefixRE = regexp.MustCompile(`^(/[A-Za-z0-9_~-][A-Za-z0-9._~-]*)+$`)

// IsValidConsoleReturnPrefix reports whether p can be a console.return_prefixes entry.
func IsValidConsoleReturnPrefix(p string) bool {
	return len(p) <= 256 && consoleReturnPrefixRE.MatchString(p)
}

// GetConsoleReturnPrefixes returns console.return_prefixes: the path prefixes on the console's
// own host (Dispatron, autopilot, ...) that the console returns to with a full-page navigation
// after a sign-in that app started with /login?redirect=<path>. Unset is
// DefaultConsoleReturnPrefixes; an entry that is not a plain path prefix is dropped, and a key
// set to an empty list (or to nothing valid) returns none. Never nil.
func GetConsoleReturnPrefixes() []string {
	if !viper.IsSet(consoleReturnPrefixes) {
		return append([]string{}, DefaultConsoleReturnPrefixes...)
	}
	out := []string{}
	seen := map[string]bool{}
	for _, p := range getStringSlice(consoleReturnPrefixes, nil) {
		p = strings.TrimSpace(p)
		if !IsValidConsoleReturnPrefix(p) || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// IsOutboundTLSVerifyEnabled reports whether outbound HTTPS requests to model
// endpoints and third-party services (InferenceX) must verify
// TLS certificates. It defaults to false to preserve compatibility with
// self-signed ingress certificates and container images that ship without an
// updated CA bundle. Security-conscious deployments can set
// tls.verify_outbound=true to enforce certificate verification.
func IsOutboundTLSVerifyEnabled() bool {
	return getBool(tlsVerifyOutbound, false)
}

// IsNotificationEnable returns whether notifications are enabled.
func IsNotificationEnable() bool {
	return getBool(notificationEnable, true)
}

// IsAlertWorkloadRecipientsEnable returns whether a workload's alerts are e-mailed to its owner and the managers of
// its workspace; off unless set, so an upgrade does not start mailing them one message per alert.
func IsAlertWorkloadRecipientsEnable() bool {
	return getBool(notificationAlertWorkloadRecipients, false)
}

// IsFaultNotificationEnable reports whether the notifications of the faults are sent.
func IsFaultNotificationEnable() bool {
	return getBool(notificationFaults, false)
}

// GetPlatformNoticeDefault reports whether a user who has not chosen is told of the trouble the platform has with the
// user's workloads.
func GetPlatformNoticeDefault() bool {
	return getBool(notificationPlatformNoticeDefault, true)
}

// GetAlertGroupWait returns how long the alerts of one rule are gathered into one notification per destination: 30
// seconds unless set, and 0, which sends each alert on its own, when set to 0 or less.
func GetAlertGroupWait() time.Duration {
	return time.Duration(max(getInt(notificationAlertGroupWaitSecond, 30), 0)) * time.Second
}

// GetNotificationConfig returns the path to the notification configuration file.
func GetNotificationConfig() string {
	return getFromFile(notificationSecretPath, "config")
}

// GetEmailRelaySubmitToken returns the token that authorizes only the e-mail relay submit route, read
// from the file at email_relay.submit_token_file on every call so a rotated Secret takes effect without
// a restart. "" when the file is not configured or not readable.
func GetEmailRelaySubmitToken() string {
	path := getString(emailRelaySubmitTokenFile, "")
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// GetSystemHost returns the host of the system. e.g. tw325.primus-safe.amd.com
func GetSystemHost() string {
	subDomainConfig := GetSubDomain()
	domainConfig := getString(domain, "")
	if subDomainConfig == "" || domainConfig == "" {
		return ""
	}
	return subDomainConfig + "." + domainConfig
}

func GetSubDomain() string {
	return getString(subDomain, "")
}

// GetIngress returns the ingress class name of the system.
func GetIngress() string {
	return getString(ingress, "")
}

func IsSSOEnable() bool {
	return getBool(ssoEnable, false)
}

// GetSSOBridgeAllowlist returns the origins (optionally with a path prefix) that the
// web login page may forward an SSO authorization code to. Empty means same origin only.
func GetSSOBridgeAllowlist() []string {
	return getStringSlice(ssoBridgeAllowlist, nil)
}

// IsSSOLoginEnable returns whether the console signs in at the OpenID Connect provider of
// sso.login (a public client with PKCE) instead of at the provider of sso.secret_path.
func IsSSOLoginEnable() bool {
	return getBool(ssoLoginEnable, false)
}

// GetSSOLoginIssuer returns the issuer of the sso.login provider; its discovery document is at
// <issuer>/.well-known/openid-configuration.
func GetSSOLoginIssuer() string {
	return strings.TrimSpace(getString(ssoLoginIssuer, ""))
}

// GetSSOLoginClientId returns the client id the console is registered with at the sso.login provider.
func GetSSOLoginClientId() string {
	return strings.TrimSpace(getString(ssoLoginClientId, ""))
}

// GetSSOLoginRedirectURI returns the console's own callback address registered at the sso.login
// provider, for example https://console.example.com/sso/callback.
func GetSSOLoginRedirectURI() string {
	return strings.TrimSpace(getString(ssoLoginRedirectURI, ""))
}

func GetSSOClientId() string {
	return getFromFile(ssoSecretPath, "id")
}

func GetSSOClientSecret() string {
	return getFromFile(ssoSecretPath, "secret")
}

func GetSSOEndpoint() string {
	return getFromFile(ssoSecretPath, "endpoint")
}

func GetSSORedirectURI() string {
	return getFromFile(ssoSecretPath, "redirect_uri")
}

func IsCICDEnable() bool {
	return getBool(cicdEnable, false)
}

func GetCICDRoleName() string {
	return getString(cicdRoleName, "")
}

func GetCICDControllerName() string {
	return getString(cicdControllerName, "")
}

// defaultDindImage is the Docker daemon image used when workload.dind_image is not configured.
const defaultDindImage = "docker:28.3.3-dind"

// GetDindImage returns the image of the Docker daemon sidecar that Docker in Pod adds to a pod on
// a kubelet node.
func GetDindImage() string {
	if image := getString(workloadDindImage, ""); image != "" {
		return image
	}
	return defaultDindImage
}

// GetCICDNoProxy returns the cluster-wide proxy bypass list merged into every
// CI/CD workload's proxy configuration, for hosts a workload cannot know about
// (package mirrors, internal registries).
func GetCICDNoProxy() string {
	return getString(cicdNoProxy, "")
}

// GetCICDProxyRelayPort returns the loopback port the CI/CD proxy relay listens on.
func GetCICDProxyRelayPort() int {
	return getInt(cicdProxyRelayPort, 3129)
}

// GetCICDFailureEnrichTimeout bounds the ARC controller log lookup that enriches a
// failed CI/CD workload. Enrichment is effectively single-shot -- a failed lookup is
// swallowed, the key is forgotten and the per-dispatch dedup map blocks a re-enqueue
// -- so the budget must cover a cross-namespace OpenSearch query under load. It runs
// on a dedicated worker queue rather than a reconcile path, so waiting costs
// enrichment latency only; the interactive log handler uses 120s for the same query.
func GetCICDFailureEnrichTimeout() time.Duration {
	return time.Duration(getInt(cicdFailureEnrichTimeoutSec, 30)) * time.Second
}

// GetModelDownloaderImage returns the image for model downloader job.
// Used for downloading models from HuggingFace and uploading to S3.
func GetModelDownloaderImage() string {
	return getString(modelDownloaderImage, "docker.io/primussafe/model-downloader:latest")
}

// GetModelCleanupImage returns the image for model cleanup job.
// Used for deleting local model files.
func GetModelCleanupImage() string {
	return getString(modelCleanupImage, "docker.io/library/alpine:3.18")
}

// GetModelMaxConcurrentDownloads returns how many model download jobs may run at the
// same time across all workspaces: 4 when unset; 0 or a negative value means no limit.
func GetModelMaxConcurrentDownloads() int {
	return getInt(modelMaxDownloads, 4)
}

// GetModelDownloadTimeoutSecond returns the timeout of a single model download job.
func GetModelDownloadTimeoutSecond() int {
	return getInt(modelDownloadTimeout, 10800)
}

// GetProxyServices returns the list of configured proxy services.
func GetProxyServices() []ProxyService {
	var services []ProxyService
	if err := viper.UnmarshalKey(proxyList, &services); err != nil {
		return []ProxyService{}
	}
	return services
}

// HostAlias is one /etc/hosts entry put into every Pod of a cluster.
type HostAlias struct {
	IP        string   `json:"ip" yaml:"ip" mapstructure:"ip"`
	Hostnames []string `json:"hostnames" yaml:"hostnames" mapstructure:"hostnames"`
}

// SaveImageCluster says where a workload of one cluster is saved as an image.
//
// Registry is where the saved image is published; the cluster's containers must reach it,
// because each uploads its own changes there, to a repository of StagingProject made for
// that export, and the image is then put together in TargetProject by mounting blobs. It
// must hold the images the containers were started from. StagingPushSecret
// ("<namespace>/<name>") holds a credential limited to StagingProject, which the
// container's upload token is minted with; CASecret ("<namespace>/<name>", key ca.crt)
// signs Registry. HostAliases resolve registry names inside the cluster's Pods where its
// DNS does not.
type SaveImageCluster struct {
	Cluster           string      `json:"cluster" yaml:"cluster" mapstructure:"cluster"`
	Registry          string      `json:"registry" yaml:"registry" mapstructure:"registry"`
	TargetProject     string      `json:"target_project" yaml:"target_project" mapstructure:"target_project"`
	StagingProject    string      `json:"staging_project" yaml:"staging_project" mapstructure:"staging_project"`
	CASecret          string      `json:"ca_secret" yaml:"ca_secret" mapstructure:"ca_secret"`
	StagingPushSecret string      `json:"staging_push_secret" yaml:"staging_push_secret" mapstructure:"staging_push_secret"`
	HostAliases       []HostAlias `json:"host_aliases" yaml:"host_aliases" mapstructure:"host_aliases"`
}

// GetSaveImageCluster returns the save-image settings of a cluster, and whether it has
// any. Settings that cannot be read are an error, not an absence.
func GetSaveImageCluster(clusterID string) (SaveImageCluster, bool, error) {
	var clusters []SaveImageCluster
	if err := viper.UnmarshalKey(saveImageClusters, &clusters); err != nil {
		return SaveImageCluster{}, false, fmt.Errorf("reading %s: %w", saveImageClusters, err)
	}
	for _, c := range clusters {
		if c.Cluster == clusterID {
			return c, true, nil
		}
	}
	return SaveImageCluster{}, false, nil
}

// GetComponents returns the list of deployable components.
func GetComponents() []string {
	val := getString(cdComponents, "")
	return removeBlank(strings.Split(val, ","))
}

// IsCDRequireApproval returns whether CD deployment requires approval from another user.
// When true, users cannot approve their own deployment requests.
// When false, users can approve their own requests (self-approval allowed).
func IsCDRequireApproval() bool {
	return getBool(cdRequireApproval, true)
}

// GetTorchFTLightHouse returns the entorypoint of torchft lighthouse.
func GetTorchFTLightHouse() string {
	return getString(torchFTLightHouse, "")
}

// GetCDJobImage returns the image for CD deployment jobs.
func GetCDJobImage() string {
	return getString(cdJobImage, "docker.io/primussafe/cd-job-runner:latest")
}

// IsTracingEnable returns whether OpenTelemetry tracing is enabled.
func IsTracingEnable() bool {
	return getBool(tracingEnable, false)
}

// GetTracingMode returns the tracing mode: "all" or "error_only".
func GetTracingMode() string {
	return getString(tracingMode, "error_only")
}

// GetTracingSamplingRatio returns the sampling ratio for trace export (0.0 to 1.0).
func GetTracingSamplingRatio() float64 {
	return getFloat(tracingSamplingRatio, 1.0)
}

// GetTracingOtlpEndpoint returns the OTLP exporter endpoint URL.
func GetTracingOtlpEndpoint() string {
	return getString(tracingOtlpEndpoint, "")
}

// RobustServiceTokenKey is the key of the Robust service token in the secret
// mounted at robust.secret_path. It is the key robust-manager's chart reads its
// own copy from (modules.robustApi.auth.writeGuard.serviceTokenSecretKey).
const RobustServiceTokenKey = "service-token"

// GetRobustServiceToken returns the shared service token the Robust API accepts
// in X-Robust-Service-Token, or "" when none is mounted. It is read on every
// call so a rotated Secret takes effect without a restart.
func GetRobustServiceToken() string {
	// Without a configured directory getFromFile would resolve the key against
	// the working directory.
	if getString(robustSecretPath, "") == "" {
		return ""
	}
	return strings.TrimSpace(getFromFile(robustSecretPath, RobustServiceTokenKey))
}

// GetRobustServiceTokenSecret returns the name of the Secret, in the SaFE
// namespace, that holds the shared service token under RobustServiceTokenKey,
// for consumers that reference it instead of reading the mount. "" when not configured.
func GetRobustServiceTokenSecret() string {
	return strings.TrimSpace(getString(robustServiceTokenSecret, ""))
}

// GetRobustManagementCluster returns the name of the Cluster CR that SaFE itself
// runs in, the only cluster allowed to reach Robust through the in-cluster
// services when its CR has no endpoint annotation. "" when not configured.
func GetRobustManagementCluster() string {
	return getString(robustManagementCluster, "")
}

// GetLangfuseProxyPublicKey returns the shared Langfuse project public key from secret.
func GetLangfuseProxyPublicKey() string {
	return getFromFile(langfuseProxySecretPath, "public_key")
}

// GetLangfuseProxySecretKey returns the shared Langfuse project secret key from secret.
func GetLangfuseProxySecretKey() string {
	return getFromFile(langfuseProxySecretPath, "secret_key")
}

// ── LLM Gateway ─────────────────────────────────────────────────────────

// IsLLMGatewayEnable returns whether LLM Gateway feature is enabled.
func IsLLMGatewayEnable() bool {
	return getBool(llmGatewayEnable, false)
}

// GetLLMGatewayEndpoint returns the LiteLLM Proxy endpoint URL (from secret file).
func GetLLMGatewayEndpoint() string {
	return getFromFile(llmGatewaySecretPath, "litellm_endpoint")
}

// GetLLMGatewayAdminKey returns the LiteLLM Master Key for admin API access (from secret file).
func GetLLMGatewayAdminKey() string {
	return getFromFile(llmGatewaySecretPath, "litellm_admin_key")
}

// GetLLMGatewayTeamID returns the global LiteLLM Team ID (from secret file).
func GetLLMGatewayTeamID() string {
	return getFromFile(llmGatewaySecretPath, "litellm_team_id")
}

// GetLLMGatewaySharedApimKeyHashes returns the ComputeApimKeyHash values of the
// APIM keys that several bindings share (from secret file, comma-separated).
func GetLLMGatewaySharedApimKeyHashes() []string {
	var hashes []string
	for _, hash := range strings.Split(getFromFile(llmGatewaySecretPath, "shared_apim_key_hashes"), ",") {
		if hash = strings.TrimSpace(hash); hash != "" {
			hashes = append(hashes, hash)
		}
	}
	return hashes
}

// GetLLMGatewaySharedApimUser returns the upstream user that requests made with a
// shared APIM key are attributed to (from secret file).
func GetLLMGatewaySharedApimUser() string {
	return strings.TrimSpace(getFromFile(llmGatewaySecretPath, "shared_apim_user"))
}

// GetLLMGatewaySummaryModel returns the LiteLLM model used to summarize a pending workload.
// An empty value disables the summary and leaves the raw evidence.
func GetLLMGatewaySummaryModel() string {
	return strings.TrimSpace(getFromFile(llmGatewaySecretPath, "summary_model"))
}

func IsMonarchEnable() bool {
	return getBool(monarchEnable, false)
}

func IsSandboxEnable() bool {
	return getBool(sandboxEnable, false)
}

func GetSandboxNamespace() string {
	return getString(sandboxNamespace, "")
}

func GetSandboxSecret() string {
	return getString(sandboxSecret, "")
}

// GetSandboxEnvdInjectorImage returns the image that installs the envd binary.
func GetSandboxEnvdInjectorImage() string {
	return getString(sandboxEnvdInjectorImage, "")
}

// SandboxAdmissionConfig is the identity assertion check the Workload webhook applies to Workloads
// created by the sandbox control plane.
type SandboxAdmissionConfig struct {
	// Creator is the username of the sandbox control plane account.
	Creator string
	// JWKS is the identity provider key set, JSON text. It is used when set; otherwise the key set is read from JWKSURL.
	JWKS string
	// JWKSURL is where the key set is read from. Empty uses https://<sub_domain>.<domain>/.well-known/jwks.json.
	JWKSURL string
	// Issuer is the expected iss of the assertion. Empty uses https://<sub_domain>.<domain>.
	Issuer string
	// Audience is the expected aud of the assertion.
	Audience string
	// TokenType is the expected typ header of the assertion.
	TokenType string
	// Algorithm is the only signature algorithm accepted.
	Algorithm string
	// Actor is the expected act.sub of the assertion, the control plane client id.
	Actor string
	// DetailType is the authorization_details type that names the Workload.
	DetailType string
	// Annotation is the Workload annotation that carries the assertion.
	Annotation string
	// Kind is the workload kind an authorization detail must name. Empty matches the Workload's own kind.
	Kind string
	// CAFile is a PEM bundle added to the key-set client's trust store. Empty uses the system pool.
	CAFile string
}

// IsSandboxAdmissionEnable reports whether sandbox Workloads are checked against the identity assertion
// and workspace membership. Disabled by default.
func IsSandboxAdmissionEnable() bool {
	return getBool(sandboxAdmissionEnabled, false)
}

// clusterOrigin is the identity provider of this cluster, https://<sub_domain>.<domain>.
// It is empty when either part is unset.
func clusterOrigin() string {
	d := strings.TrimSpace(getString(domain, ""))
	sub := strings.TrimSpace(getString(subDomain, ""))
	if d == "" || sub == "" {
		return ""
	}
	return "https://" + sub + "." + d
}

// GetSandboxAdmissionConfig returns the sandbox.admission settings with their defaults applied.
func GetSandboxAdmissionConfig() SandboxAdmissionConfig {
	origin := clusterOrigin()
	jwksURL := strings.TrimSpace(getString(sandboxAdmissionJWKSURL, ""))
	if jwksURL == "" {
		if origin != "" {
			jwksURL = origin + "/.well-known/jwks.json"
		}
	}
	issuer := strings.TrimSpace(getString(sandboxAdmissionIssuer, ""))
	if issuer == "" {
		issuer = origin
	}
	return SandboxAdmissionConfig{
		Creator:    strings.TrimSpace(getString(sandboxAdmissionCreator, "")),
		JWKS:       getString(sandboxAdmissionJWKS, ""),
		JWKSURL:    jwksURL,
		Issuer:     issuer,
		Audience:   strings.TrimSpace(getString(sandboxAdmissionAudience, "")),
		TokenType:  strings.TrimSpace(getString(sandboxAdmissionTokenType, "")),
		Algorithm:  strings.TrimSpace(getString(sandboxAdmissionAlgorithm, "")),
		Actor:      strings.TrimSpace(getString(sandboxAdmissionActor, "")),
		DetailType: strings.TrimSpace(getString(sandboxAdmissionDetailType, "")),
		Annotation: strings.TrimSpace(getString(sandboxAdmissionAnnotation, "")),
		Kind:       strings.TrimSpace(getString(sandboxAdmissionKind, "")),
		CAFile:     strings.TrimSpace(getString(sandboxAdmissionCAFile, "")),
	}
}

// ── External execution capacity ─────────────────────────────────────────

// IsExternalExecutionEnable reports whether external execution capacity is admitted.
// Disabled by default: with the flag off, external objects are rejected at admission and
// no capacity demand is published, so a half-deployed integration cannot dispatch work.
func IsExternalExecutionEnable() bool {
	return getBool(externalExecutionEnabled, false)
}

// GetExternalObservationMaxAge caps how long a provider observation stays usable once the
// provider stops reporting, backstopping the validUntil the provider sets for itself.
func GetExternalObservationMaxAge() time.Duration {
	return time.Duration(getInt(externalExecutionObservationMaxAge, 120)) * time.Second
}

// GetExternalWorkspaceResync bounds how long an external workspace goes without a
// reconcile. The controller's own fifteen minute backstop would let a stale provider
// observation stay counted as available capacity for that long.
func GetExternalWorkspaceResync() time.Duration {
	return time.Duration(getInt(externalExecutionWorkspaceResync, 30)) * time.Second
}

// IsExternalUserDirMountsEnable reports whether an external Pod mounts, from a hostpath volume
// with enableUserDir or sharedPaths, only its user directory and the volume's shared paths, each
// as its own hostPath at the path it has inside the volume, instead of the whole volume.
// Off by default: the provider must first admit a hostPath below an approved root (and mount it
// without following symlinks), and must allow a user directory only to that user's Pods.
func IsExternalUserDirMountsEnable() bool {
	return getBool(externalExecutionUserDirMounts, false)
}

// ── MCP (Model Context Protocol) ────────────────────────────────────────

func IsMCPEnable() bool {
	return getBool(mcpEnable, false)
}

func GetMCPBasePath() string {
	return getString(mcpBasePath, "/api/v1/safe-mcp/mcp")
}

func GetMCPInstructions() string {
	return getString(mcpInstructions, "")
}

func GetMCPAllowedOrigins() []string {
	return getStrings(mcpAllowedOrigins)
}

func GetMonarchClientRole() string {
	return getString(monarchClientRole, "")
}

// ── Model Optimization (Hyperloom via PrimusClaw) ───────────────────────

// IsModelOptimizationEnable reports whether the Model Optimization feature
// (which orchestrates Hyperloom runs on PrimusClaw) should register its
// REST + SSE routes and database-backed task store.
func IsModelOptimizationEnable() bool {
	return getBool(modelOptimizationEnable, false)
}

// GetModelOptimizationClawBaseURL returns the base URL used to reach the
// PrimusClaw backend, e.g. "https://core42.primus-safe.amd.com/claw-api/v1".
// Precedence: direct config key > secret file "claw_base_url" > derived from global.sub_domain + global.domain.
func GetModelOptimizationClawBaseURL() string {
	if v := getString(modelOptimizationClawBaseURL, ""); v != "" {
		return v
	}
	if v := getFromFile(modelOptimizationSecretPath, "claw_base_url"); v != "" {
		return v
	}
	d := getString(domain, "")
	if d == "" {
		return ""
	}
	sub := getString(subDomain, "")
	if sub != "" {
		return "https://" + sub + "." + d + "/claw-api/v1"
	}
	return "https://" + d + "/claw-api/v1"
}

// GetModelOptimizationClawAPIKey returns the bearer token used to authenticate
// against PrimusClaw. Stored as a secret file entry "claw_api_key".
func GetModelOptimizationClawAPIKey() string {
	return getFromFile(modelOptimizationSecretPath, "claw_api_key")
}

// GetModelOptimizationClawAgentID returns the default Claw agent identifier.
// Defaults to "agent_default" to match the Claw backend default.
func GetModelOptimizationClawAgentID() string {
	if v := getString(modelOptimizationClawAgentID, ""); v != "" {
		return v
	}
	return "agent_default"
}

// GetModelOptimizationDefaultWorkspace returns the Claw workspace used for
// sandbox scheduling when the client request omits a workspace hint.
func GetModelOptimizationDefaultWorkspace() string {
	return getString(modelOptimizationDefaultWS, "control-plane-sandbox")
}

// GetModelOptimizationMaxConcurrent returns the soft limit on how many
// optimization tasks a single workspace can have running simultaneously.
// Non-positive values disable the limit.
func GetModelOptimizationMaxConcurrent() int {
	return getInt(modelOptimizationConcurrency, 1024)
}

// GetModelOptimizationClawPluginID returns the Claw plugin ID for the
// Hyperloom GPU plugin. When set, the optimization handler attaches this
// plugin_id to outgoing messages so that Claw resolves resource_gpu
// (image, cpu, memory, GPU count) from the plugin definition instead of
// requiring the caller to pass sandbox_image / resource_gpu explicitly.
// Returns 0 when unconfigured (plugin attachment is skipped).
func GetModelOptimizationClawPluginID() int {
	return getInt(modelOptimizationClawPluginID, 4)
}

// Authentication. auth.mode selects the path. External, the default, authenticates with the
// configured chain and takes platform roles from group mappings. Builtin uses local accounts.
const (
	// AuthModeBuiltin is local accounts, sign-in and the platform roles stored on user objects.
	AuthModeBuiltin = "builtin"
	// AuthModeExternal authenticates with the configured authenticator chain.
	AuthModeExternal = "external"
)

// AuthenticatorConfig is one entry of auth.authenticators. Type selects the
// mechanism ("oidc", "introspection" or "builtin"); the other fields apply to one type each.
// Durations are Go duration strings such as "30s" or "30m".
type AuthenticatorConfig struct {
	Type string `json:"type" yaml:"type" mapstructure:"type"`
	Name string `json:"name" yaml:"name" mapstructure:"name"`

	// oidc: validate JWTs from one issuer. introspection: Issuer also names the issuer whose
	// discovery document gives the endpoint (when URL is empty) and whose tokens are accepted.
	Issuer        string `json:"issuer" yaml:"issuer" mapstructure:"issuer"`
	Audience      string `json:"audience" yaml:"audience" mapstructure:"audience"`
	JWKSURL       string `json:"jwks_url" yaml:"jwks_url" mapstructure:"jwks_url"`
	JWKSCacheTTL  string `json:"jwks_cache_ttl" yaml:"jwks_cache_ttl" mapstructure:"jwks_cache_ttl"`
	ClockSkew     string `json:"clock_skew" yaml:"clock_skew" mapstructure:"clock_skew"`
	IDClaim       string `json:"id_claim" yaml:"id_claim" mapstructure:"id_claim"`
	UsernameClaim string `json:"username_claim" yaml:"username_claim" mapstructure:"username_claim"`
	EmailClaim    string `json:"email_claim" yaml:"email_claim" mapstructure:"email_claim"`
	GroupsClaim   string `json:"groups_claim" yaml:"groups_claim" mapstructure:"groups_claim"`
	TeamsClaim    string `json:"teams_claim" yaml:"teams_claim" mapstructure:"teams_claim"`

	// introspection: OAuth 2.0 token introspection (RFC 7662) at URL, authenticated with a client id
	// and a client secret read from a file (a mounted Secret).
	URL              string `json:"url" yaml:"url" mapstructure:"url"`
	CABundle         string `json:"ca_bundle" yaml:"ca_bundle" mapstructure:"ca_bundle"` // PEM text or a file path
	ClientID         string `json:"client_id" yaml:"client_id" mapstructure:"client_id"`
	ClientIDFile     string `json:"client_id_file" yaml:"client_id_file" mapstructure:"client_id_file"` // used when client_id is empty
	ClientSecretFile string `json:"client_secret_file" yaml:"client_secret_file" mapstructure:"client_secret_file"`
	Timeout          string `json:"timeout" yaml:"timeout" mapstructure:"timeout"`
	CacheTTL         string `json:"cache_ttl" yaml:"cache_ttl" mapstructure:"cache_ttl"`
	CacheNegativeTTL string `json:"cache_negative_ttl" yaml:"cache_negative_ttl" mapstructure:"cache_negative_ttl"`
	StaleIfError     string `json:"stale_if_error" yaml:"stale_if_error" mapstructure:"stale_if_error"`

	// introspection: Audience (above) is required and is what the answer's "aud", or its
	// "client_id" when it has no "aud", must name. AllowMissingAudience accepts an answer
	// that names none, such as an API key's; an answer that names another audience is refused.
	AllowMissingAudience bool `json:"allow_missing_audience" yaml:"allow_missing_audience" mapstructure:"allow_missing_audience"`
}

// AuthGroupMapping maps an identity group to SaFE roles, evaluated on every request.
// Workspaces, when set, scope the mapping: the user gets access to them, and the
// "workspace-admin" role means managing them.
type AuthGroupMapping struct {
	Group      string   `json:"group" yaml:"group" mapstructure:"group"`
	Roles      []string `json:"roles" yaml:"roles" mapstructure:"roles"`
	Workspaces []string `json:"workspaces" yaml:"workspaces" mapstructure:"workspaces"`
}

// GetAuthMode returns auth.mode. builtin selects local accounts and is the value of an empty
// setting. Call CheckAuthMode at start-up: any other value is refused there.
func GetAuthMode() string {
	mode, err := parseAuthMode()
	if err != nil {
		return ""
	}
	return mode
}

// PlatformKeyCreationAllowed reports whether this process may mint a new platform API key.
// External mode looks up existing keys only.
func PlatformKeyCreationAllowed() bool {
	return GetAuthMode() != AuthModeExternal
}

// CheckAuthMode rejects an auth.mode that is set and is neither builtin nor external.
// An empty value is builtin.
func CheckAuthMode() error {
	_, err := parseAuthMode()
	return err
}

// parseAuthMode reads auth.mode. An empty value is builtin.
func parseAuthMode() (string, error) {
	raw := strings.TrimSpace(getString(authMode, ""))
	switch {
	case raw == "" || strings.EqualFold(raw, AuthModeBuiltin):
		return AuthModeBuiltin, nil
	case strings.EqualFold(raw, AuthModeExternal):
		return AuthModeExternal, nil
	default:
		return "", fmt.Errorf("auth.mode %q must be builtin or external", raw)
	}
}

// GetAuthenticators returns the authenticator chain, in order. A chain that cannot be
// read is an error: the caller must not fall back to another mode.
func GetAuthenticators() ([]AuthenticatorConfig, error) {
	var list []AuthenticatorConfig
	if err := viper.UnmarshalKey(authAuthenticators, &list); err != nil {
		return nil, fmt.Errorf("reading %s: %w", authAuthenticators, err)
	}
	return list, nil
}

// isolatedUser is the platform group of the identity service that isolates a user, and the role of the same name.
const isolatedUser = "isolated-user"

// GetAuthGroupMappings returns the group to role mappings: those configured, and the group isolated-user to the role of
// the same name. This one needs no configuration, because without it such a user would silently keep the default role.
func GetAuthGroupMappings() ([]AuthGroupMapping, error) {
	var list []AuthGroupMapping
	if err := viper.UnmarshalKey(authGroupMappings, &list); err != nil {
		return nil, fmt.Errorf("reading %s: %w", authGroupMappings, err)
	}
	return append(list, AuthGroupMapping{Group: isolatedUser, Roles: []string{isolatedUser}}), nil
}

// GetAuthKeyActors returns auth.key_actors: the client ids of the parties that may, with a delegated token,
// call POST /auth/verify and receive the keys of the user the token acts for. Blank entries are dropped.
// The list is empty by default, and then no delegated token may call it.
func GetAuthKeyActors() []string { return getStringSlice(authKeyActors, nil) }

// GetDataplaneDebugAgentUsers returns dataplane.debug_agent.users: the ids of the users that read every
// cluster's data plane through the apiserver as the Debug Agent, read-only and rate limited. Empty by
// default, and then only system administrators read; a deployment lists the id its identity provider or the
// built-in user store actually gave the Debug Agent.
func GetDataplaneDebugAgentUsers() []string {
	return getStringSlice(dataplaneDebugAgentUsers, nil)
}

// GetOpsAgentClientIds returns ops_agent.client_ids: the identity client ids that
// may call POST /clusters/{id}/ops-read and POST /nodes/{id}/ops-read. Exact match, no wildcards.
// Empty by default, and then nobody may.
func GetOpsAgentClientIds() []string {
	return getStringSlice(opsAgentClientIds, nil)
}

// GetOpsAgentViaClientIds returns ops_agent.via_client_ids: the identity client ids that may pass on a request of
// a client in ops_agent.client_ids, with a token exchanged from the one of that client. Exact match, no wildcards.
// Empty by default, and then such a client has to call directly.
func GetOpsAgentViaClientIds() []string {
	return getStringSlice(opsAgentViaClientIds, nil)
}

// GetDataplaneDebugAgentRate returns dataplane.debug_agent.rate: the requests a second each of those users
// may send to one cluster's data plane through one apiserver replica, 5 by default; 0 refuses them all.
func GetDataplaneDebugAgentRate() float64 { return getFloat(dataplaneDebugAgentRate, 5) }

// GetDataplaneDebugAgentBurst returns dataplane.debug_agent.burst: the requests each of those users may
// send to one cluster at once above the rate, through one apiserver replica, 5 by default.
func GetDataplaneDebugAgentBurst() int { return getInt(dataplaneDebugAgentBurst, 5) }

// GetAuthAPIKeysURL returns auth.api_keys_url: the path on the console's own origin (for example
// /api/v1/apikeys) where the deployment routes API key creation, listing and revocation to the identity
// provider when authentication is external. Empty (the default) means nothing is routed there and the
// console offers no key creation. Only a path counts: anything else (an absolute URL, a protocol relative
// "//host", a value without the leading slash) is taken as not set, so the console never sends the session
// to an origin the operator did not mean.
func GetAuthAPIKeysURL() string {
	url := strings.TrimSpace(getString(authAPIKeysURL, ""))
	if !strings.HasPrefix(url, "/") || strings.HasPrefix(url, "//") || strings.ContainsAny(url, "\\ \t\r\n?#") {
		return ""
	}
	return strings.TrimRight(url, "/")
}

// GetAuthLoginURL returns auth.login_url, where the console sends users to sign in when
// authentication is external. External mode requires it.
func GetAuthLoginURL() string { return getString(authLoginURL, "") }

// DefaultAuthLogoutURL is the identity service's logout on the console host, used when auth.logout_url is
// unset or blank.
const DefaultAuthLogoutURL = "/identity/api/v1/logout"

// GetAuthLogoutURL returns auth.logout_url, or DefaultAuthLogoutURL when blank: where the console ends the
// identity provider's session when authentication is external. Only a path on the console's own origin is
// returned, since the browser sends its session there; any other value gives "".
func GetAuthLogoutURL() string {
	url := stringOr(authLogoutURL, DefaultAuthLogoutURL)
	if !strings.HasPrefix(url, "/") || strings.HasPrefix(url, "//") || strings.ContainsAny(url, "\\ \t\r\n?#") {
		return ""
	}
	return url
}

// AllowOIDCOnly reports auth.allow_oidc_only. Off by default: an external chain then needs
// an introspection or builtin authenticator.
func AllowOIDCOnly() bool { return getBool(authAllowOIDCOnly, false) }

// DefaultAuthConnection is the identity connection of the SSO sign-in, used when auth.connection is unset or blank.
const DefaultAuthConnection = "okta-amd"

// GetAuthConnection returns auth.connection, or DefaultAuthConnection when blank.
func GetAuthConnection() string { return stringOr(authConnection, DefaultAuthConnection) }

// DefaultAccountsURL and DefaultKeysConsoleURL are the identity console's pages for accounts and
// API keys, used when auth.accounts_url or auth.keys_console_url is unset or blank.
const (
	DefaultAccountsURL    = "/identity/#accounts"
	DefaultKeysConsoleURL = "/identity/#keys"
)

// GetAuthAccountsURL returns auth.accounts_url, or DefaultAccountsURL when blank, when it is a path or an http(s) URL.
func GetAuthAccountsURL() string { return consoleURL(stringOr(authAccountsURL, DefaultAccountsURL)) }

// GetAuthKeysConsoleURL returns auth.keys_console_url, or DefaultKeysConsoleURL when blank, when it is a path or an http(s) URL.
func GetAuthKeysConsoleURL() string {
	return consoleURL(stringOr(authKeysConsoleURL, DefaultKeysConsoleURL))
}

// stringOr returns the trimmed value of key, or def when it is unset or blank.
func stringOr(key, def string) string {
	if v := strings.TrimSpace(getString(key, "")); v != "" {
		return v
	}
	return def
}

// consoleURL keeps a path or an absolute http(s) URL and drops anything else.
func consoleURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") && !strings.ContainsAny(raw, "\\ \t\r\n") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return raw
}

// DefaultSCIMTokenSecret is the Secret the apiserver creates for the SCIM bearer token
// when auth.scim.token_secret is unset.
const DefaultSCIMTokenSecret = "primus-safe-scim-token"

// IsSCIMEnabled reports auth.scim.enabled. A missing value is enabled.
func IsSCIMEnabled() bool { return getBool(authSCIMEnabled, true) }

// GetSCIMIdentityURL returns auth.scim.identity_url with no trailing slash.
// Empty means the identity base is derived from the introspection authenticator.
func GetSCIMIdentityURL() string { return trimURL(getString(authSCIMIdentityURL, "")) }

// GetSCIMPublicURL returns auth.scim.public_url with no trailing slash: the base
// the identity service calls, appending /Users/{id}.
func GetSCIMPublicURL() string { return trimURL(getString(authSCIMPublicURL, "")) }

// GetSCIMTokenSecret returns the name of the Secret that holds the SCIM bearer token.
func GetSCIMTokenSecret() string {
	name := strings.TrimSpace(getString(authSCIMTokenSecret, DefaultSCIMTokenSecret))
	if name == "" {
		return DefaultSCIMTokenSecret
	}
	return name
}

// trimURL drops surrounding space and a trailing slash.
func trimURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// GetRBACSubjectPrefix returns rbac.subject_prefix, prepended to user ids and group names in the
// Kubernetes RBAC subjects that project workspace membership. Default "primus:".
func GetRBACSubjectPrefix() string { return getString(rbacSubjectPrefix, "primus:") }
