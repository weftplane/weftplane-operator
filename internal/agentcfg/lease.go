package agentcfg

import "strings"

// Gateway lease materialization contract shared by the controller, adapters,
// and agent runtime (§7.5).
const (
	LeaseSecretPrefix = "wp-gw-lease-"
	LeaseTokenKey     = "token"
	LeaseMountPath    = "/var/run/wfp/lease"
	LeaseTokenPath    = LeaseMountPath + "/" + LeaseTokenKey
	LeaseTokenFileEnv = "WFP_GATEWAY_TOKEN_FILE"
	SandboxLeaseEnv   = "WP_LEASE_FILE"
)

// LeaseSecretName returns the per-release Secret that carries the gateway
// lease token.
func LeaseSecretName(releaseName string) string {
	return LeaseSecretPrefix + strings.TrimSpace(releaseName)
}

// LeaseTokenPathFromEnv resolves the mounted lease-token path. A configured
// env value must be an absolute path; the default is the design mount path.
func LeaseTokenPathFromEnv(lookup func(string) string) string {
	if lookup != nil {
		for _, key := range []string{LeaseTokenFileEnv, SandboxLeaseEnv} {
			if p := strings.TrimSpace(lookup(key)); p != "" && strings.HasPrefix(p, "/") {
				return p
			}
		}
	}
	return LeaseTokenPath
}
