// Package secretenv expands combined secrets: env SECRETS and each SECRETS_<NAME>
// hold a JSON object of env names to values, mounted from one Secret Manager
// secret so a service needs a few secrets rather than one per value.
package secretenv

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Load sets each key from those objects, unless the env already has a value
// other than the placeholder "unset" (a separately mounted secret wins).
func Load() error {
	var names []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name == "SECRETS" || strings.HasPrefix(name, "SECRETS_") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		var m map[string]string
		if err := json.Unmarshal([]byte(os.Getenv(name)), &m); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for k, v := range m {
			if cur := strings.TrimSpace(os.Getenv(k)); cur != "" && cur != "unset" {
				continue
			}
			if err := os.Setenv(k, v); err != nil {
				return fmt.Errorf("%s: %s: %w", name, k, err)
			}
		}
		os.Unsetenv(name)
	}
	return nil
}
