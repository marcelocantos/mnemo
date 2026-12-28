// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin && cgo

package backgroundcmd

/*
#cgo CFLAGS: -Wno-deprecated-declarations
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <stdlib.h>
#include <Security/Security.h>

static OSStatus loginKeychainStatus(const char *path, SecKeychainStatus *flags) {
	Boolean previous;
	OSStatus status = SecKeychainGetUserInteractionAllowed(&previous);
	if (status != errSecSuccess) return status;
	status = SecKeychainSetUserInteractionAllowed(false);
	if (status != errSecSuccess) return status;

	SecKeychainRef login = NULL;
	status = SecKeychainOpen(path, &login);
	if (status == errSecSuccess) {
		status = SecKeychainGetStatus(login, flags);
		CFRelease(login);
	}
	OSStatus restore = SecKeychainSetUserInteractionAllowed(previous);
	return status == errSecSuccess ? restore : status;
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"
)

// Serialize calls because SecKeychain's interaction setting is process-wide.
var loginKeychainProbe keychainProbe

func loginKeychainUnlocked() (bool, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return false, err
	}
	path := C.CString(filepath.Join(home, "Library", "Keychains", "login.keychain-db"))
	defer C.free(unsafe.Pointer(path))

	var flags C.SecKeychainStatus
	if status := C.loginKeychainStatus(path, &flags); status != C.errSecSuccess {
		return false, fmt.Errorf("login keychain status: OSStatus %d", int(status))
	}
	return flags&C.kSecUnlockStateStatus != 0, nil
}

func checkLoginKeychain() error {
	unlocked, err := boundedKeychainCall(context.Background(), &loginKeychainProbe, keychainProbeTimeout, loginKeychainUnlocked)
	if err != nil {
		return err
	}
	if !unlocked {
		return errors.New("login keychain is locked")
	}
	return nil
}
