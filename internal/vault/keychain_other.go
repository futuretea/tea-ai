//go:build !darwin && !linux && !windows

package vault

import "context"

type unsupportedKeychainStore struct{}

func defaultKeychainStore() MasterKeyStore { return unsupportedKeychainStore{} }

func (unsupportedKeychainStore) GetMasterKey(context.Context) ([]byte, error) {
	return nil, ErrKeychainUnavailable
}

func (unsupportedKeychainStore) SetMasterKey(context.Context, []byte) error {
	return ErrKeychainUnavailable
}
