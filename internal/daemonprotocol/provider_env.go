package daemonprotocol

import (
	"maps"
	"slices"
	"strings"
)

const ProviderEnvVar = "OMNARA_DAEMON_PROVIDER_ENV"

func FormatProviderEnv(sources map[string]string) string {
	entries := make([]string, 0, len(sources))
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		entries = append(entries, name+"="+sources[name])
	}
	return strings.Join(entries, ",")
}

func ParseProviderEnv(value string) map[string]string {
	sources := map[string]string{}
	for _, entry := range strings.Split(value, ",") {
		if name, source, ok := strings.Cut(entry, "="); ok && name != "" && source != "" {
			sources[name] = source
		}
	}
	return sources
}
