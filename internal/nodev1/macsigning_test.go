package nodev1

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"projectmesh.io/mesh-cli/internal/meshapi"
	"projectmesh.io/mesh-cli/internal/sandbox"
)

// fakeMacKeychain stands in for securityKeychain where neither the
// `security` binary nor a real macOS user exists (CI, Linux): Create
// writes a plain file at path and Import appends what it was given to
// it, so a test can read what a real keychain would hold; Delete
// removes it and is recorded, so a test can tell the lease's end
// actually asked for the keychain's own removal, not merely that its
// directory was swept.
type fakeMacKeychain struct {
	mu      sync.Mutex
	created []string
	deleted []string
}

func (f *fakeMacKeychain) Create(path, password string) error {
	if password == "" {
		return errors.New("fake keychain: create with no password")
	}
	f.mu.Lock()
	f.created = append(f.created, path)
	f.mu.Unlock()
	return os.WriteFile(path, []byte("keychain "+password+"\n"), 0o600)
}

func (f *fakeMacKeychain) Import(path, certPath, certPassword string) error {
	if certPassword == "" {
		return errors.New("fake keychain: import with no certificate password")
	}
	cert, err := os.ReadFile(certPath)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, append([]byte("imported "+certPassword+" "), cert...)...), 0o600)
}

func (f *fakeMacKeychain) Delete(path string) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, path)
	f.mu.Unlock()
	return os.Remove(path)
}

func (f *fakeMacKeychain) wasDeleted(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.deleted {
		if p == path {
			return true
		}
	}
	return false
}

// macSigningBrief is a mobile_build lease whose offer carries every one
// of MacSigningRefs.
func macSigningBrief(b *meshapi.Brief) {
	b.Kind = "runsheet/mobile_build"
	b.FinishTool, b.FinishSchema = "", nil
	b.Access = &meshapi.Access{MacSigning: MacSigningRefs}
}

// carryMacSigning has the fake answer every one of MacSigningRefs with
// its own material.
func carryMacSigning(l *fakeLatchkey, cert, profile []byte, certPassword, keychainPassword string) {
	l.setCarried(MacSigningCertificateRef, forJobCredential{Fields: map[string]string{"p12_base64": base64.StdEncoding.EncodeToString(cert)}})
	l.setCarried(MacSigningCertificatePasswordRef, forJobCredential{Fields: map[string]string{"password": certPassword}})
	l.setCarried(MacSigningProvisioningProfileRef, forJobCredential{Fields: map[string]string{"profile_base64": base64.StdEncoding.EncodeToString(profile)}})
	l.setCarried(MacSigningKeychainPasswordRef, forJobCredential{Fields: map[string]string{"password": keychainPassword}})
}

// A mobile_build lease on the macOS lane, its offer carrying the four
// signing refs (macsigning.go), has its certificate, its password, the
// provisioning profile and its own temporary keychain's password asked
// of Latchkey and written only under the lease's own directory or its
// temporary keychain — never anywhere else, and never on the wire
// (goal a-mac-node-builds-ios-and-android-apps, acceptance check 1).
// A ref the fake refuses hands the lease back before any session runs,
// the cause naming which kind of refusal it was, mirroring ADR-046's
// existing TestInject* cases for the same two causes (inject_test.go).
func TestMacSigningFetchesAndRemovesCredentials(t *testing.T) {
	cert := []byte("fake p12 certificate bytes")
	profile := []byte("fake mobileprovision bytes")
	const certPassword = "cert-secret-0001"
	const keychainPassword = "keychain-secret-0001"

	t.Run("fetched under the lease's own directory or its temporary keychain, gone once it ends", func(t *testing.T) {
		sess := finishingSession("claude-haiku-4-5")
		var signingDir, keychainPath string
		sess.inspect = func(spec SessionSpec) {
			leaseDir := filepath.Dir(spec.Workspace)
			signingDir = macSigningDir(leaseDir)
			keychainPath = filepath.Join(signingDir, "mesh-signing.keychain-db")

			got, err := os.ReadFile(filepath.Join(signingDir, "profile.mobileprovision"))
			if err != nil || string(got) != string(profile) {
				t.Errorf("the provisioning profile during the lease: %v, %q", err, got)
			}
			if _, err := os.Stat(filepath.Join(signingDir, "cert.p12")); !os.IsNotExist(err) {
				t.Errorf("the certificate's bare file outlived its import into the keychain: %v", err)
			}
			kc, err := os.ReadFile(keychainPath)
			if err != nil || !strings.Contains(string(kc), certPassword) || !strings.Contains(string(kc), string(cert)) {
				t.Errorf("the temporary keychain during the lease: %v, %q", err, kc)
			}
		}
		g := newRig(t, sess)
		g.rt.MacLane = true
		fake := &fakeMacKeychain{}
		g.rt.MacKeychain = fake
		carryMacSigning(g.latchkey, cert, profile, certPassword, keychainPassword)

		job := g.offer(t, macSigningBrief)
		if err := run(t, g, context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := g.fake.Ended(g.fake.LeaseOf(job)); got != "finish" {
			t.Fatalf("the lease ended %q, hand-backs %s", got, g.fake.Calls("hand-back"))
		}
		if signingDir == "" {
			t.Fatal("the session never ran to see its signing material")
		}
		if _, err := os.Stat(signingDir); !os.IsNotExist(err) {
			t.Fatalf("the lease's signing material outlived it: %v", err)
		}
		if !fake.wasDeleted(keychainPath) {
			t.Fatal("the lease's temporary keychain was never deleted, only its directory swept")
		}
	})

	t.Run("a refused ref hands the lease back before any session runs", func(t *testing.T) {
		for _, tc := range []struct {
			refusal carriedRefusal
			cause   string
		}{
			{carriedRefusal{http.StatusForbidden, "purpose_not_granted"}, meshapi.CauseProduct},
			{carriedRefusal{http.StatusBadGateway, "vendor_unreachable"}, meshapi.CauseCredentialTimeout},
		} {
			t.Run(tc.refusal.code, func(t *testing.T) {
				sess := finishingSession("claude-haiku-4-5")
				g := newRig(t, sess)
				g.rt.MacLane = true
				g.rt.MacKeychain = &fakeMacKeychain{}
				carryMacSigning(g.latchkey, cert, profile, certPassword, keychainPassword)
				g.latchkey.refuseCarried = map[string]carriedRefusal{MacSigningCertificateRef: tc.refusal}

				job := g.offer(t, macSigningBrief)
				if err := run(t, g, context.Background()); err != nil {
					t.Fatal(err)
				}
				hb := onlyHandBack(t, g, job)
				if hb.Cause != tc.cause {
					t.Fatalf("handed back %q (%s), want %q", hb.Cause, hb.Reason, tc.cause)
				}
				if !strings.Contains(hb.Reason, MacSigningCertificateRef) {
					t.Fatalf("the reason %q does not name the refused ref", hb.Reason)
				}
				if len(sess.specs) != 0 {
					t.Fatalf("the session ran %d time(s) before its signing material was had", len(sess.specs))
				}
			})
		}
	})
}

// `security -i` reads one command per line (runSecurityInteractive):
// a certificate or keychain password carrying a newline, carriage
// return or NUL byte would end its own create-keychain/import line
// early and let the rest of the value be read as a further, fully
// privileged `security` command in the same session — on the mac
// lane's shared, per-tenant-unisolated operator account. A password
// shaped this way is refused before anything is written and before the
// keychain is ever touched, the same way a Latchkey refusal is (ADR-046
// amendment 2026-12-07).
func TestMacSigningRefusesControlCharactersInPasswords(t *testing.T) {
	cert := []byte("fake p12 certificate bytes")
	profile := []byte("fake mobileprovision bytes")

	for _, tc := range []struct {
		name             string
		certPassword     string
		keychainPassword string
		wantRef          string
	}{
		{"a newline in the certificate password", "secret\nunlock-keychain -p x /other/keychain-db", "keychain-secret-0001", MacSigningCertificatePasswordRef},
		{"a carriage return in the keychain password", "cert-secret-0001", "secret\rdefault-keychain -s /other/keychain-db", MacSigningKeychainPasswordRef},
		{"a NUL byte in the certificate password", "secret\x00unlock-keychain", "keychain-secret-0001", MacSigningCertificatePasswordRef},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := finishingSession("claude-haiku-4-5")
			g := newRig(t, sess)
			g.rt.MacLane = true
			fake := &fakeMacKeychain{}
			g.rt.MacKeychain = fake
			carryMacSigning(g.latchkey, cert, profile, tc.certPassword, tc.keychainPassword)

			job := g.offer(t, macSigningBrief)
			if err := run(t, g, context.Background()); err != nil {
				t.Fatal(err)
			}
			hb := onlyHandBack(t, g, job)
			if hb.Cause != meshapi.CauseProduct {
				t.Fatalf("handed back %q (%s), want %q", hb.Cause, hb.Reason, meshapi.CauseProduct)
			}
			if !strings.Contains(hb.Reason, tc.wantRef) {
				t.Fatalf("the reason %q does not name the refused ref", hb.Reason)
			}
			if len(sess.specs) != 0 {
				t.Fatalf("the session ran %d time(s) before its password was validated", len(sess.specs))
			}
			if len(fake.created) != 0 {
				t.Fatalf("the keychain was created before its password was validated: %v", fake.created)
			}
		})
	}
}

// A mobile_build lease's signing material is one of its own pod's
// declared Mounts (macSigningMount, podsession.go), the same
// write-confined mechanism its tenant cache overlays use, rather than
// a bare sibling of the pod's HOME its mount set would never otherwise
// name (goal a-mac-node-builds-ios-and-android-apps, item 7,
// evaluation of attempt 1's clause 1). This now holds for every lease
// openLeasePod opens a pod for — a Podman-sandboxed one, and, since
// item 6 of this goal wired --mac-lane to the darwin Runtime's pod
// instead of running the lease unsandboxed, a --mac-lane one too: there
// is no code path left that treats a --mac-lane mobile_build lease as
// pod-less, so this test runs both.
func TestMacSigningDirIsTheLeasesPodsOwnMount(t *testing.T) {
	for _, tc := range []struct {
		name    string
		macLane bool
	}{
		{"a Podman-sandboxed lease", false},
		{"a --mac-lane lease (the darwin Runtime's pod, item 6)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := testRuntime(t)
			rt.MacLane = tc.macLane
			ws := t.TempDir()
			if out, err := exec.Command("git", "-C", ws, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("git init: %v %s", err, out)
			}
			leaseID := "lease-mac"
			b := &meshapi.Brief{
				JobID: "job-" + leaseID, LeaseID: leaseID, LeaseN: 1, Kind: "runsheet/mobile_build",
				Product: "runsheet", Tenant: "acme", Resources: meshapi.Resources{CPUs: 1, MemGB: 1},
				Access: &meshapi.Access{MacSigning: MacSigningRefs},
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var closers []func() error
			defer func() {
				for _, c := range closers {
					c()
				}
			}()
			lp, err := rt.openLeasePod(ctx, b, ws, nil, func(_ string, c func() error) { closers = append(closers, c) })
			if err != nil {
				t.Fatalf("openLeasePod: %v", err)
			}

			dir := macSigningDir(rt.leaseDir(leaseID))
			var found *sandbox.Mount
			for _, m := range lp.sess.Mounts(ws) {
				if m.Source == dir {
					found = &m
					break
				}
			}
			if found == nil {
				t.Fatalf("the lease's signing directory %s is not one of its pod's own mounts: %+v", dir, lp.sess.Mounts(ws))
			}
			if found.Target != dir {
				t.Fatalf("the signing mount's target %s != its source %s", found.Target, dir)
			}
			if found.ReadOnly {
				t.Fatal("the signing mount is read-only; the lease's temporary keychain needs write access so it can be deleted")
			}

			// A lease with no mac signing in its access names no such
			// mount at all: openLeasePod does not add one for every
			// lease, only one that needs it.
			lp2, err := rt.openLeasePod(ctx, &meshapi.Brief{
				JobID: "job-plain", LeaseID: "lease-plain", LeaseN: 1, Kind: "validate",
				Product: "runsheet", Tenant: "acme", Resources: meshapi.Resources{CPUs: 1, MemGB: 1},
			}, ws, nil, func(_ string, c func() error) { closers = append(closers, c) })
			if err != nil {
				t.Fatalf("openLeasePod: %v", err)
			}
			for _, m := range lp2.sess.Mounts(ws) {
				if m.Source == dir || strings.Contains(m.Source, "mac-signing") {
					t.Fatalf("a lease with no mac signing access got a signing mount: %+v", m)
				}
			}
		})
	}
}

// securityKeychain's Create and Import never put the keychain password
// or the certificate's unlock password on `security`'s own argv:
// another process sharing this host's operator account can read a
// process's command line (`ps`, `/proc/<pid>/cmdline`), and the mac
// lane has no per-tenant OS-user isolation to stop it (AGENTS.md).
// This test stands a fake `security` in for the real binary — a shell
// script that records its own argv and drains its stdin to separate
// files — and checks both passwords land only in the stdin log, never
// the argv one (ADR-046 amendment 2026-12-07).
func TestSecurityKeychainNeverPutsSecretsOnArgv(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no /bin/sh on this host")
	}
	dir := t.TempDir()
	argvLog := filepath.Join(dir, "argv.log")
	stdinLog := filepath.Join(dir, "stdin.log")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + argvLog + "\n" +
		"cat >> " + stdinLog + "\n"
	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "security")
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	const keychainPassword = "super-secret-keychain-pw"
	const certPassword = "super-secret-cert-pw"
	kc := securityKeychain{}
	if err := kc.Create(filepath.Join(dir, "x.keychain-db"), keychainPassword); err != nil {
		t.Fatalf("Create: %v", err)
	}
	certPath := filepath.Join(dir, "cert.p12")
	if err := os.WriteFile(certPath, []byte("cert bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := kc.Import(filepath.Join(dir, "x.keychain-db"), certPath, certPassword); err != nil {
		t.Fatalf("Import: %v", err)
	}

	argv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatalf("reading the fake's argv log: %v", err)
	}
	if strings.Contains(string(argv), keychainPassword) || strings.Contains(string(argv), certPassword) {
		t.Fatalf("a password reached security's own argv: %q", argv)
	}
	stdin, err := os.ReadFile(stdinLog)
	if err != nil {
		t.Fatalf("reading the fake's stdin log: %v", err)
	}
	if !strings.Contains(string(stdin), keychainPassword) {
		t.Fatalf("the keychain password never reached security's stdin: %q", stdin)
	}
	if !strings.Contains(string(stdin), certPassword) {
		t.Fatalf("the certificate password never reached security's stdin: %q", stdin)
	}
}
