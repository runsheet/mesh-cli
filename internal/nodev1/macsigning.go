package nodev1

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// The macOS lane fetches mobile signing material from Latchkey per
// lease (ADR-021, goal a-mac-node-builds-ios-and-android-apps, item 3):
// a mobile_build lease whose offer's access names every one of
// MacSigningRefs has its signing certificate, the password that unlocks
// it, the mobile provisioning profile and the password this lease's
// own temporary keychain is created with asked of Latchkey on the
// lease's session token, the same POST .../for-job {credential_ref}
// inject.go's carried credentials ask on (ADR-046) — a ref Latchkey
// will not give hands the lease back injectFailed's credential_timeout
// or product before anything is written, mirroring inject.go's own
// carried-credential refusal.
//
// Unlike a carried Secret, this material is never an egress.InjectRule
// on the lease's tunnel: it is never on the wire, and no request of the
// session's ever carries it. It is written once, under the lease's own
// directory — the certificate imported into a keychain of the lease's
// own rather than left a bare file, the profile a plain file next to
// it — for the session's own build tools (codesign, xcodebuild) to
// read directly by path, and removed whole, the keychain included, the
// moment the lease ends (goal acceptance check 3's credential half).
//
// A lease that actually runs in a pod (openLeasePod, podsession.go —
// any Podman-sandboxed mobile_build lease, whatever OS the node runs)
// has this directory shared onto that pod as its own named mount
// (macSigningMount), the same write-confined mechanism its tenant cache
// overlays get, rather than a bare sibling of the pod's HOME that
// neither a Podman bind mount nor a Seatbelt profile's write rules
// would otherwise name. A --mac-lane lease opens no pod at all
// (maclane.go; ADR-021 decision 2, confirmed against this code
// 2026-12-04: a trusted-kind lease runs exactly as any other
// unsandboxed session does, no new isolation primitive for macOS) — for
// it, this directory is simply a path under the lease's own job
// directory on the host, 0700 with 0600 files inside it, readable by
// the node's own operator account and by nothing else: the same
// confinement ADR 006 and ADR-021 decision 3 already give any
// unsandboxed session's credentials, no stronger, so another lease's
// session running concurrently as that same account on the same mini
// could still read it for as long as it lives. Removed whole either
// way the moment the lease ends.

// The four refs a mobile_build lease's access.mac_signing names, in no
// particular order.
const (
	// MacSigningCertificateRef's fields carry p12_base64: the signing
	// certificate, base64-encoded.
	MacSigningCertificateRef = "mac_signing_certificate"
	// MacSigningCertificatePasswordRef's fields carry password: the
	// password that unlocks MacSigningCertificateRef's certificate.
	MacSigningCertificatePasswordRef = "mac_signing_certificate_password"
	// MacSigningProvisioningProfileRef's fields carry profile_base64:
	// the mobile provisioning profile, base64-encoded.
	MacSigningProvisioningProfileRef = "mac_signing_provisioning_profile"
	// MacSigningKeychainPasswordRef's fields carry password: the
	// password the lease's own temporary keychain is created with.
	MacSigningKeychainPasswordRef = "mac_signing_keychain_password"
)

// MacSigningRefs are every ref macSigningNeeded requires present, in
// the order they are asked of Latchkey.
var MacSigningRefs = []string{
	MacSigningCertificateRef,
	MacSigningCertificatePasswordRef,
	MacSigningProvisioningProfileRef,
	MacSigningKeychainPasswordRef,
}

// macSigningNeeded says the brief's access names every one of
// MacSigningRefs: a lease naming none, or only some, of them is
// unaffected by this file.
func macSigningNeeded(b *meshapi.Brief) bool {
	if b.Access == nil {
		return false
	}
	for _, ref := range MacSigningRefs {
		if !slices.Contains(b.Access.MacSigning, ref) {
			return false
		}
	}
	return true
}

// macKeychain is the lease's own temporary keychain for its signing
// certificate: securityKeychain shells out to the `security` a Mac
// carries; a test's fake stands in for it where neither the binary nor
// a real macOS user exists.
type macKeychain interface {
	// Create makes a fresh keychain at path, protected by password.
	Create(path, password string) error
	// Import adds certPath's identity, certPassword unlocking it, to
	// the keychain at path.
	Import(path, certPath, certPassword string) error
	// Delete removes the keychain at path.
	Delete(path string) error
}

// securityKeychain is macKeychain on the real `security` binary: the
// lease's own temporary keychain is a plain file at path, never added
// to any search list, so nothing but a caller naming its path by hand
// ever opens it.
type securityKeychain struct{}

func (securityKeychain) Create(path, password string) error {
	return exec.Command("security", "create-keychain", "-p", password, path).Run()
}

func (securityKeychain) Import(path, certPath, certPassword string) error {
	return exec.Command("security", "import", certPath, "-k", path, "-P", certPassword, "-T", "/usr/bin/codesign").Run()
}

func (securityKeychain) Delete(path string) error {
	return exec.Command("security", "delete-keychain", path).Run()
}

// macKeychainOf is MacKeychain, or securityKeychain with none set.
func (r *Runtime) macKeychainOf() macKeychain {
	if r.MacKeychain != nil {
		return r.MacKeychain
	}
	return securityKeychain{}
}

// macSigningDir is where a lease's signing material is written: its
// own directory, removed whole when the lease ends the same as its
// workspace (lease.go).
func macSigningDir(leaseDir string) string { return filepath.Join(leaseDir, "mac-signing") }

// fetchMacSigning asks Latchkey for every ref macSigningNeeded found
// and writes its material under leaseDir, registering its removal with
// keep. A ref Latchkey will not give returns before anything is
// written: injectFailed's credential_timeout or product (causes.go),
// mirroring inject.go's carried credentials (ADR-046's TestInject*
// cases). Nothing, including the keychain, outlives the lease: keep's
// release removes it all.
func (r *Runtime) fetchMacSigning(ctx context.Context, b *meshapi.Brief, tokens *sessionTokens, leaseDir string, keep func(string, func() error)) error {
	if !macSigningNeeded(b) {
		return nil
	}
	creds := make(map[string]*forJobCredential, len(MacSigningRefs))
	for _, ref := range MacSigningRefs {
		c, err := tokens.CredentialForJob(ctx, ref)
		if err != nil {
			return injectFailed(ref, err)
		}
		creds[ref] = c
	}
	cert, err := base64.StdEncoding.DecodeString(creds[MacSigningCertificateRef].Fields["p12_base64"])
	if err != nil {
		return injectFailed(MacSigningCertificateRef, fmt.Errorf("its p12_base64 field: %w", err))
	}
	profile, err := base64.StdEncoding.DecodeString(creds[MacSigningProvisioningProfileRef].Fields["profile_base64"])
	if err != nil {
		return injectFailed(MacSigningProvisioningProfileRef, fmt.Errorf("its profile_base64 field: %w", err))
	}
	certPassword := creds[MacSigningCertificatePasswordRef].Fields["password"]
	keychainPassword := creds[MacSigningKeychainPasswordRef].Fields["password"]

	dir := macSigningDir(leaseDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("the lease's signing material: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "profile.mobileprovision"), profile, 0o600); err != nil {
		return fmt.Errorf("the lease's provisioning profile: %w", err)
	}
	certPath := filepath.Join(dir, "cert.p12")
	if err := os.WriteFile(certPath, cert, 0o600); err != nil {
		return fmt.Errorf("the lease's signing certificate: %w", err)
	}
	keychainPath := filepath.Join(dir, "mesh-signing.keychain-db")
	kc := r.macKeychainOf()
	if err := kc.Create(keychainPath, keychainPassword); err != nil {
		return fmt.Errorf("the lease's temporary keychain: %w", err)
	}
	if err := kc.Import(keychainPath, certPath, certPassword); err != nil {
		kc.Delete(keychainPath)
		return fmt.Errorf("the lease's temporary keychain: importing its certificate: %w", err)
	}
	// the p12 file's job is done once its identity is in the keychain:
	// removed now, rather than left for the lease's own end, so its
	// bytes are on disk for the shortest time this can manage
	if err := os.Remove(certPath); err != nil {
		r.logf("nodev1: lease %s: removing its signing certificate's file: %v", b.LeaseID, err)
	}
	keep("the lease's mac signing material", func() error {
		kc.Delete(keychainPath)
		return os.RemoveAll(dir)
	})
	return nil
}
