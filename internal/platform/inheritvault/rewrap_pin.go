package inheritvault

import (
	"context"

	json "encoding/json/v2"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/inheritvaultkey"
)

// RewrapToPIN opens a password based key with oldPassword and protects it
// with a vault PIN from then on. The wrapped key and its secret kind change
// in one statement, so the key is either still fully password based or fully
// PIN based. Entries stay readable: the key pair and its version do not
// change.
//
// ErrDecrypt means that oldPassword does not open the key. ErrNoKey means
// that there is no password based key, or none any more because another call
// changed it meanwhile; nothing is overwritten then. Nothing can fail after
// the key is stored, so the caller learns of every change it has to log.
func (s *Store) RewrapToPIN(ctx context.Context, userID string, oldPassword, pin []byte) (*Unlocked, error) {
	row, err := s.loadKeyRow(ctx, userID)
	if err != nil {
		return nil, err
	}
	if row.SecretKind != inheritvaultkey.SecretKindPassword {
		return nil, ErrNoKey
	}
	k, err := wrappedFromRow(row)
	if err != nil {
		return nil, err
	}
	priv, err := unwrapPrivateKeyContext(ctx, s.master, k, oldPassword)
	if err != nil {
		return nil, err
	}
	u := &Unlocked{UserID: k.UserID, KeyVersion: k.KeyVersion, PublicKey: k.PublicKey, SecretKind: SecretKindPIN, priv: priv}
	if err := s.storePINWrap(ctx, k, priv, pin); err != nil {
		u.Close()
		return nil, err
	}
	return u, nil
}

// storePINWrap replaces the password wrap k with one made from pin. The old
// wrap is part of the condition: every wrap has its own salt and nonce, so of
// two calls that opened the same wrap only one can replace it.
func (s *Store) storePINWrap(ctx context.Context, k *WrappedKey, priv, pin []byte) error {
	nk, err := rewrapContext(ctx, s.master, k, priv, pin)
	if err != nil {
		return err
	}
	params, err := json.Marshal(nk.KDF)
	if err != nil {
		return err
	}
	n, err := s.db.InheritVaultKey.Update().
		Where(
			inheritvaultkey.UserIDEQ(k.UserID),
			inheritvaultkey.KeyVersionEQ(k.KeyVersion),
			inheritvaultkey.SecretKindEQ(inheritvaultkey.SecretKindPassword),
			inheritvaultkey.WrappedPrivateKeyEQ(k.WrappedPrivate),
		).
		SetWrappedPrivateKey(nk.WrappedPrivate).
		SetSecretKind(inheritvaultkey.SecretKindPin).
		SetKdfParams(string(params)).
		SetMasterKeyVersion(nk.MasterKeyVersion).
		SetUpdatedAt(s.now()).
		Save(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNoKey
	}
	return nil
}
