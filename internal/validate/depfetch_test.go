package validate

import (
	"strings"
	"testing"
)

// A module proxy, a package registry or a tool registry refusing a
// step's own fetch is classified ClassInfrastructure, its reason naming
// the host — never the change under test (goal
// a-refused-module-or-package-or-tool-fetch-fails-its-step-as-infrastructure).
func TestDependencyFetchRefusalClassifiesInfrastructure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		output string
		host   string
	}{
		{
			name: "go module proxy",
			output: "go: downloading github.com/pkg/errors v0.9.1\n" +
				"main.go:3:8: github.com/pkg/errors@v0.9.1: Get \"https://proxy.golang.org/github.com/pkg/errors/@v/v0.9.1.zip\": Forbidden\n",
			host: "proxy.golang.org",
		},
		{
			name: "npm registry",
			output: "npm error code E403\n" +
				"npm error 403 403 Forbidden - GET https://registry.npmjs.org/is-odd - You do not have permission to fetch this resource\n" +
				"npm error A complete log of this run can be found in: /root/.npm/_logs/latest.log\n",
			host: "registry.npmjs.org",
		},
		{
			name: "terraform provider registry",
			output: "Initializing provider plugins...\n" +
				"Error: Failed to query available provider packages\n\n" +
				"Could not retrieve the list of available versions for provider\n" +
				"hashicorp/random: could not query provider registry for\n" +
				"registry.terraform.io/hashicorp/random: 403 Forbidden\n",
			host: "registry.terraform.io",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			class, reason := ClassifyDependencyFetchRefusal(tc.output)
			if class != ClassInfrastructure {
				t.Fatalf("ClassifyDependencyFetchRefusal(%q) class = %q, want %q", tc.name, class, ClassInfrastructure)
			}
			if !strings.Contains(reason, tc.host) {
				t.Fatalf("ClassifyDependencyFetchRefusal(%q) reason = %q, does not name %q", tc.name, reason, tc.host)
			}
		})
	}
}

// An ordinary failing assertion's output — no dependency-manager host
// or refusal words in it — is never classified ClassInfrastructure by
// this path: only a real fetch refusal's words, paired with the host
// they refused, trigger it.
func TestDependencyFetchRefusalLeavesOrdinaryFailuresUnclassified(t *testing.T) {
	output := "--- FAIL: TestAdd (0.00s)\n" +
		"    add_test.go:12: Add(2, 2) = 5, want 4\n" +
		"FAIL\n" +
		"FAIL\texample.com/widgets\t0.003s\n"
	class, reason := ClassifyDependencyFetchRefusal(output)
	if class != "" || reason != "" {
		t.Fatalf("ClassifyDependencyFetchRefusal(ordinary failure) = (%q, %q), want (\"\", \"\")", class, reason)
	}
}
