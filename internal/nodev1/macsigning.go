package nodev1

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"projectmesh.io/mesh-cli/internal/meshapi"
)

// The macOS lane fetches mobile signing material from Latchkey per
// lease (ADR-021, goal a-mac-node-builds-ios-and-android-apps, item 7):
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
// Every mobile_build lease opens a pod (openLeasePod, podsession.go):
// a Podman-sandboxed one on Linux, and, since item 6 of this goal wired
// `mesh node run --mac-lane` to the darwin Runtime instead of running
// the lease unsandboxed on the node's own operator account, a
// --mac-lane lease too (maclane.go sets Runtime.Pods the same way
// --sandbox does, just on a different sandbox.Runtime). So this
// directory is always shared onto the lease's own pod as its own named
// mount (macSigningMount, podsession.go), the same write-confined
// mechanism its tenant cache overlays get, on either lane — never a
// bare sibling of the pod's HOME that neither a Podman bind mount nor
// a Seatbelt profile's write rules would otherwise name. Removed whole
// the moment the lease ends either way.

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
//
// Create and Import never put the keychain password or the
// certificate's unlock password on `security`'s own command line:
// `ps`/`/proc/<pid>/cmdline` hand a process's argv to any other
// process sharing this host's operator account (the mac lane has no
// Linux-style per-tenant OS-user isolation; AGENTS.md), which would
// let a co-resident process recover the password and, with it, decrypt
// the keychain-db this file also leaves briefly on disk — the one
// thing the carried-credential model above is built to keep out of
// reach ("held in the relay process's memory alone"). `security -i`
// reads whole commands, password included, from its own stdin instead
// (a documented escape from the argv problem: the oskeychain project
// uses the same `-i` stdin channel for `add-generic-password`), so the
// password is never in this process's argv or environment — only on a
// pipe private to the child.
type securityKeychain struct{}

// runSecurityInteractive runs `security -i`, feeding it cmds one per
// line on stdin and nothing on argv. Its own error (an exit status) is
// safe to return as is: unlike stderr, which can echo a bad line back,
// nothing here captures or propagates `security`'s stderr, so a cmds
// entry carrying a password never reaches a log or a hand-back reason
// through this path.
func runSecurityInteractive(cmds ...string) error {
	cmd := exec.Command("security", "-i")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	for _, line := range cmds {
		if _, err := io.WriteString(stdin, line+"\n"); err != nil {
			stdin.Close()
			_ = cmd.Wait()
			return err
		}
	}
	if err := stdin.Close(); err != nil {
		_ = cmd.Wait()
		return err
	}
	return cmd.Wait()
}

// securityQuote quotes s the way `security -i`'s own line parser
// expects a token that may hold spaces or quotes: wrapped in double
// quotes, its own backslashes and double quotes escaped.
func securityQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		if r == '"' || r == '\\' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

// macSigningPasswordClean refuses ref's password when it carries a
// newline, carriage return or NUL byte: `security -i` reads one
// command per line (runSecurityInteractive), and securityQuote's
// quoting only escapes `"` and `\`, so an embedded newline is not a
// quoting problem but a protocol one — it ends the line early and
// lets whatever follows be read as a further, fully-privileged
// `security` command in the same session, on the mac lane's shared,
// per-tenant-unisolated operator account. Since this value is
// tenant-supplied (the job's own Latchkey configuration, not anything
// Mesh or Latchkey itself produced), a value shaped this way is the
// product's to fix, not the infrastructure's: refused credentialError
// product, before anything is written, naming ref.
func macSigningPasswordClean(ref, password string) error {
	if !strings.ContainsAny(password, "\r\n\x00") {
		return nil
	}
	return &credentialError{err: fmt.Errorf("the credential %s the job's access names carries a newline, carriage return or NUL byte, which security -i's line-oriented stdin protocol cannot accept", ref), product: true}
}

func (securityKeychain) Create(path, password string) error {
	line := fmt.Sprintf("create-keychain -p %s %s", securityQuote(password), securityQuote(path))
	if err := runSecurityInteractive(line); err != nil {
		return fmt.Errorf("security create-keychain: %w", err)
	}
	return nil
}

func (securityKeychain) Import(path, certPath, certPassword string) error {
	line := fmt.Sprintf("import %s -k %s -P %s -T %s", securityQuote(certPath), securityQuote(path), securityQuote(certPassword), securityQuote("/usr/bin/codesign"))
	if err := runSecurityInteractive(line); err != nil {
		return fmt.Errorf("security import: %w", err)
	}
	return nil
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
// keep. A ref Latchkey will not give, or whose certificate or keychain
// password macSigningPasswordClean refuses, returns before anything is
// written: injectFailed's credential_timeout or product, or
// macSigningPasswordClean's product (causes.go), mirroring inject.go's
// carried credentials (ADR-046's TestInject* cases). Nothing, including
// the keychain, outlives the lease: keep's release removes it all.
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
	if err := macSigningPasswordClean(MacSigningCertificatePasswordRef, certPassword); err != nil {
		return err
	}
	if err := macSigningPasswordClean(MacSigningKeychainPasswordRef, keychainPassword); err != nil {
		return err
	}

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
