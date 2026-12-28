//go:build windows

package vault

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	winCredTarget          = "tea-ai/vault-master-key-v1"
	winCredUser            = "tea-ai"
	credTypeGeneric        = 1
	credPersistLocalMach   = 2
)

type winCredential struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        windows.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

var (
	advapi32DLL = windows.NewLazySystemDLL("advapi32.dll")
	credReadW   = advapi32DLL.NewProc("CredReadW")
	credWriteW  = advapi32DLL.NewProc("CredWriteW")
	credFree    = advapi32DLL.NewProc("CredFree")
)

type windowsKeychainStore struct{}

func defaultKeychainStore() MasterKeyStore { return windowsKeychainStore{} }

func (windowsKeychainStore) GetMasterKey(_ context.Context) ([]byte, error) {
	target, err := windows.UTF16PtrFromString(winCredTarget)
	if err != nil {
		return nil, err
	}
	var cred *winCredential
	ok, _, callErr := credReadW.Call(uintptr(unsafe.Pointer(target)), credTypeGeneric, 0, uintptr(unsafe.Pointer(&cred)))
	runtime.KeepAlive(target)
	if ok == 0 {
		if errors.Is(callErr, windows.ERROR_NOT_FOUND) {
			return nil, ErrMasterKeyMissing
		}
		return nil, fmt.Errorf("%w: CredReadW failed: %v", ErrKeychainUnavailable, callErr)
	}
	defer func() { _, _, _ = credFree.Call(uintptr(unsafe.Pointer(cred))) }()
	if cred.CredentialBlobSize == 0 || cred.CredentialBlob == nil {
		return nil, ErrMasterKeyMissing
	}
	blob := append([]byte(nil), unsafe.Slice(cred.CredentialBlob, cred.CredentialBlobSize)...)
	key, err := hex.DecodeString(string(blob))
	if err != nil || len(key) != masterKeyBytes {
		return nil, fmt.Errorf("%w: malformed Windows credential blob", ErrKeychainUnavailable)
	}
	return key, nil
}

func (windowsKeychainStore) SetMasterKey(_ context.Context, key []byte) error {
	target, err := windows.UTF16PtrFromString(winCredTarget)
	if err != nil {
		return err
	}
	user, err := windows.UTF16PtrFromString(winCredUser)
	if err != nil {
		return err
	}
	blob := []byte(hex.EncodeToString(key))
	cred := winCredential{
		Type:               credTypeGeneric,
		TargetName:         target,
		UserName:           user,
		CredentialBlobSize: uint32(len(blob)),
		CredentialBlob:     &blob[0],
		Persist:            credPersistLocalMach,
	}
	ok, _, callErr := credWriteW.Call(uintptr(unsafe.Pointer(&cred)), 0)
	runtime.KeepAlive(&cred)
	runtime.KeepAlive(target)
	runtime.KeepAlive(user)
	runtime.KeepAlive(blob)
	if ok == 0 {
		return fmt.Errorf("%w: CredWriteW failed: %v", ErrKeychainUnavailable, callErr)
	}
	return nil
}
