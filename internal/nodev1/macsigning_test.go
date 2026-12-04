package nodev1

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"projectmesh.io/mesh-cli/internal/meshapi"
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
	deleted []string
}

func (f *fakeMacKeychain) Create(path, password string) error {
	if password == "" {
		return errors.New("fake keychain: create with no password")
	}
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
// (goal a-mac-node-builds-ios-and-android-apps, acceptance check 3's
// credential half). A ref the fake refuses hands the lease back before
// any session runs, the cause naming which kind of refusal it was,
// mirroring ADR-046's existing TestInject* cases for the same two
// causes (inject_test.go).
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
