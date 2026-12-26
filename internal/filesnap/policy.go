// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"bytes"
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

// Within reports whether path is dir or inside it.
func Within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}
