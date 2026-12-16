// Package livetunnel connects live machine tests to the runner's authenticated origin.
// Only binaries built with the live tag can enable the tunnel.
package livetunnel

// Secret is a host-scoped outbound proxy credential. Providers either inject
// Header directly or bind Name to a placeholder in the guest's Env variable.
type Secret struct {
	Name, Env, Header, Value string
}
