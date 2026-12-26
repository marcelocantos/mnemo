// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Policy decides which files may be kept. It is an allowlist: a path that
// is under none of Roots is never opened. Inside a root, the credential
// rules are a tripwire on top of git's own ignore rules, not the boundary.
type Policy struct {
	// Roots are absolute directories. Nothing outside them is read.
	Roots []string
	// Exclude are absolute directories inside a root that are never read.
	Exclude []string
	// Home is the user's home folder. No root may hold it: it has keys,
	// mail and browser profiles in it.
	Home string

	// excludeIDs are Exclude as the disk knows them. The same directory
	// can be named in other ways: in another letter case, say.
	excludeIDs []os.FileInfo
}

// resolved returns the policy with real paths, which are what the rules
// are applied to, and with the roots it refuses left out. The error says what is
// wrong with any root. It reads the disk, and is done again now and then because links change.
func (p Policy) resolved() (Policy, error) {
	out := Policy{Home: p.Home}
	var refused []error
	for _, r := range p.Roots {
		r = real(filepath.Clean(r))
		if err := p.tooBroad(r); err != nil {
			refused = append(refused, err)
			continue
		}
		// It stays a root, as it may be on a volume that comes back. But
		// it may be a slip in the config, and then nothing is ever kept.
		if _, err := os.Stat(r); err != nil {
			refused = append(refused, fmt.Errorf("root is away: %w", err))
		}
		out.Roots = append(out.Roots, r)
	}
	for _, x := range p.Exclude {
		x = filepath.Clean(x)
		out.Exclude = append(out.Exclude, x)
		if r := real(x); r != x {
			out.Exclude = append(out.Exclude, r)
		}
		if fi, err := os.Stat(x); err == nil {
			out.excludeIDs = append(out.excludeIDs, fi)
		}
	}
	return out, errors.Join(refused...)
}

// tooBroad says why root, a real path, may not be a root, or nil.
func (p Policy) tooBroad(root string) error {
	if p.Home == "" {
		return nil
	}
	home := real(p.Home)
	broad := Within(home, root)
	if fi, err := os.Stat(root); err == nil {
		// Compared on the disk too: /System/Volumes/Data/Users is /Users.
		for dir := home; !broad; dir = filepath.Dir(dir) {
			if up, err := os.Stat(dir); err == nil {
				broad = os.SameFile(up, fi)
			}
			if dir == filepath.Dir(dir) {
				break
			}
		}
	}
	if broad {
		return fmt.Errorf("root %s is too broad: it holds the home folder; name the directories that hold work", root)
	}
	return nil
}

func (p Policy) excluded(fi os.FileInfo) bool {
	for _, x := range p.excludeIDs {
		if os.SameFile(x, fi) {
			return true
		}
	}
	return false
}

// covers reports whether files in the tree at path can be under a root.
func (p Policy) covers(path string) bool {
	for _, r := range p.Roots {
		if Within(r, path) {
			return true // the tree starts above the root
		}
	}
	return p.Root(path) != ""
}

// real resolves the links in a path, as far as the path exists.
func real(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(real(parent), filepath.Base(p))
}

// credentialNames match any component of a path, in any letter case. The
// list is cv's (snapshot.go), which had a review of its own.
var credentialNames = []string{
	".env*", "*.env", "*.pem", "*.key", "*.p12", "*.keystore", ".netrc", ".npmrc",
	"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", "id_ecdsa_sk", "id_ed25519_sk", "credentials*.json",
	"*.p8", "*.pfx", "*.jks", "_netrc", ".pypirc", ".git-credentials", ".ssh", ".aws", ".gnupg", ".azure",
	"application_default_credentials.json", "service-account*.json", "client_secret*.json",
	"*.keychain", "*.keychain-db", "*.token", "token.json",
	".credentials.json", ".dev.vars", ".mcp.json", ".pgpass", ".vault-token", ".*_history", "*.tfstate", "*.tfstate.*",
	"*.kdbx", "*.mobileprovision",
}

// credentialPaths match the end of a path.
var credentialPaths = []string{".config/gcloud", ".docker/config.json", ".kube/config", ".config/gh/hosts.yml", ".cargo/credentials*"}

// Root returns the configured root path is under, or "".
func (p Policy) Root(path string) string {
	for _, x := range p.Exclude {
		if Within(path, x) {
			return ""
		}
	}
	best := ""
	for _, r := range p.Roots {
		if Within(path, r) && len(r) > len(best) {
			best = r
		}
	}
	return best
}

// CredentialName says why the path looks like a secret, or "".
func CredentialName(path string) string {
	parts := strings.Split(strings.ToLower(filepath.ToSlash(path)), "/")
	for _, name := range parts {
		for _, pattern := range credentialNames {
			if ok, _ := filepath.Match(pattern, name); ok {
				return "looks like a credential (" + pattern + ")"
			}
		}
	}
	for i := range parts {
		for _, pattern := range credentialPaths {
			want := strings.Split(pattern, "/")
			if i+len(want) > len(parts) {
				continue
			}
			hit := true
			for j, w := range want {
				if ok, _ := filepath.Match(w, parts[i+j]); !ok {
					hit = false
					break
				}
			}
			if hit {
				return "looks like a credential (" + pattern + ")"
			}
		}
	}
	return ""
}

// CredentialContent says why the bytes are a private key, or "". A file
// is a key when it starts with a key header, or is a PEM bundle or JSON
// document holding one. Source code that quotes a header is not.
func CredentialContent(b []byte) string {
	head := bytes.TrimLeft(b, " \t\r\n\ufeff")
	pem := bytes.HasPrefix(head, []byte("-----"+"BEGIN "))
	if (pem || bytes.HasPrefix(head, []byte("{"))) && bytes.Contains(b, []byte("PRIVATE KEY")) {
		return "holds a private key"
	}
	if bytes.HasPrefix(head, []byte("---- BEGIN SSH2 ENCRYPTED PRIVATE KEY")) ||
		bytes.HasPrefix(head, []byte("PuTTY-User-Key-File-")) {
		return "holds a private key"
	}
	return ""
}

// Within reports whether path is dir or inside it. Nothing is inside "".
func Within(path, dir string) bool {
	return dir != "" && (path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator)))
}
