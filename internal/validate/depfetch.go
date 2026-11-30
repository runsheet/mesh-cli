package validate

import (
	"regexp"
	"strings"
)

// A refused dependency fetch is infrastructure, not the change (goal
// a-refused-module-or-package-or-tool-fetch-fails-its-step-as-infrastructure):
// a module proxy, package registry or tool registry refusing a step's
// own fetch — the relay's egress rule refusing the host (ADR-045) or
// the host itself answering the request with a 401/403/407 — is never
// the code under test failing, the same distinction EnvironmentKindOf
// draws for a credential or an image pull refused. ClassifyDependencyFetchRefusal
// reads a step's own combined output for it, by its words alone, since
// the manager's exit code is its own (go's 1, npm's 1, terraform's 1)
// and carries no sign of why.

// dependencyFetchHosts are the hosts a module, package or tool manager
// fetches from, checked in this order: proxy.golang.org and
// sum.golang.org for `go build`/`go test`/`go mod download`,
// registry.npmjs.org for npm/pnpm/yarn, and registry.terraform.io,
// releases.hashicorp.com and checkpoint-api.hashicorp.com for
// `terraform init` and its own version checkpoint.
var dependencyFetchHosts = []string{
	"proxy.golang.org",
	"sum.golang.org",
	"registry.npmjs.org",
	"registry.terraform.io",
	"releases.hashicorp.com",
	"checkpoint-api.hashicorp.com",
}

// fetchRefusalWords is a host refusing a fetch, in the words the fetch
// itself prints: an HTTP status a proxy or registry answers a blocked
// request with, or the relay's own CONNECT refusal (egress.go,
// "relay: egress refused: …") in front of it.
var fetchRefusalWords = regexp.MustCompile(`(?i)\bforbidden\b|\bunauthorized\b|\b40[137]\b|egress refused`)

// ClassifyDependencyFetchRefusal reads output — a step's combined,
// redacted stdout and stderr — for a dependency manager's own fetch
// refused by its host: one of dependencyFetchHosts named in output,
// together with fetchRefusalWords somewhere in it (never one without
// the other: a host's name alone is an ordinary successful fetch's log
// line too, and a refusal's words alone name nothing to blame). Class
// is ClassInfrastructure and reason names the first host output names,
// in dependencyFetchHosts' order; "", "" for output with neither — an
// ordinary code failure, never read as infrastructure by this path.
func ClassifyDependencyFetchRefusal(output string) (class, reason string) {
	if !fetchRefusalWords.MatchString(output) {
		return "", ""
	}
	for _, host := range dependencyFetchHosts {
		if strings.Contains(output, host) {
			return ClassInfrastructure, "dependency fetch refused: " + host
		}
	}
	return "", ""
}
