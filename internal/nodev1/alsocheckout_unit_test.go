package nodev1

import (
	"path/filepath"
	"testing"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

func TestShortRepoName(t *testing.T) {
	for _, tc := range []struct{ repo, want string }{
		{"runsheet/runsheet", "runsheet"},
		{"acme/lib", "lib"},
		{"solo", "solo"},
	} {
		if got := shortRepoName(tc.repo); got != tc.want {
			t.Errorf("shortRepoName(%q) = %q, want %q", tc.repo, got, tc.want)
		}
	}
}

func TestEnvWord(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"runsheet", "RUNSHEET"},
		{"acme-lib", "ACME_LIB"},
		{"a.b/c", "A_B_C"},
	} {
		if got := envWord(tc.in); got != tc.want {
			t.Errorf("envWord(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestAlsoCheckoutEnvVar(t *testing.T) {
	if got := alsoCheckoutEnvVar("runsheet", "runsheet/runsheet"); got != "RUNSHEET_ALSO_RUNSHEET_DIR" {
		t.Fatalf("alsoCheckoutEnvVar = %q", got)
	}
	if got := alsoCheckoutEnvVar("conform", "acme/lib"); got != "CONFORM_ALSO_LIB_DIR" {
		t.Fatalf("alsoCheckoutEnvVar = %q", got)
	}
}

func TestAlsoCheckoutDir(t *testing.T) {
	want := filepath.Join("/leases/lse_1", "also", "lib")
	if got := alsoCheckoutDir("/leases/lse_1", "acme/lib"); got != want {
		t.Fatalf("alsoCheckoutDir = %q, want %q", got, want)
	}
}

func TestAlsoCheckoutEnvAndRepos(t *testing.T) {
	if got := alsoCheckoutRepos(&meshapi.Brief{}); got != nil {
		t.Fatalf("a brief with no git names also_checkout repos: %v", got)
	}
	b := &meshapi.Brief{Product: "conform", Git: &meshapi.Git{Repo: "acme/fixture", AlsoCheckout: []meshapi.AlsoCheckout{
		{Repo: "acme/lib", SHA: "deadbeef"},
	}}}
	if got := alsoCheckoutRepos(b); len(got) != 1 || got[0].Repo != "acme/lib" {
		t.Fatalf("alsoCheckoutRepos = %+v", got)
	}
	env := alsoCheckoutEnv(b, "/leases/lse_1")
	want := "CONFORM_ALSO_LIB_DIR=" + filepath.Join("/leases/lse_1", "also", "lib")
	if len(env) != 1 || env[0] != want {
		t.Fatalf("alsoCheckoutEnv = %v, want [%q]", env, want)
	}
	if got := alsoCheckoutEnv(&meshapi.Brief{}, "/leases/lse_1"); got != nil {
		t.Fatalf("a brief naming no also_checkout gets no env: %v", got)
	}
}

func TestAlsoCheckoutAccess(t *testing.T) {
	res := alsoCheckoutResult{Repo: "acme/lib", SHA: "deadbeef", Dir: "/x", EnvVar: "CONFORM_ALSO_LIB_DIR"}
	rec := alsoCheckoutAccess(res)
	if rec.Kind != "git" || rec.Repo != "acme/lib" || rec.Service != "also_checkout" || len(rec.Refs) != 1 || rec.Refs[0] != "deadbeef" || rec.Outcome != "ok" {
		t.Fatalf("alsoCheckoutAccess = %+v", rec)
	}
}
