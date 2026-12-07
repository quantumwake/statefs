// Pending-delete signatures (RFC-0029 I-10, security ledger SR-48): the
// directory signs each pending delete it hands a member through the
// settings pull, and the member checks it with the same verify key it
// already holds for tickets. Nothing else proves the settings answer to
// the member — the hop is plain HTTP inside the cluster — so a forged or
// replayed answer cannot make a member delete a namespace the owner never
// asked to delete (I-10).
package ticket

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
)

// pendingDeleteTag is the purpose tag every signed pending delete begins
// with. A ticket signs its raw JSON body, which begins
// with '{', so no ticket signature can verify as a pending delete, and no
// pending-delete signature as a ticket.
const pendingDeleteTag = "statefs/pending-delete/v1\n"

// pendingDeleteMessage is the signed bytes, the wire contract the
// directory and the member must build identically:
//
//	"statefs/pending-delete/v1\n"
//	uint32 big-endian len(group)     group
//	uint32 big-endian len(namespace) namespace
//	uint32 big-endian len(pendingID) pendingID
//	int64  big-endian expiresUnix    (8 bytes, unix seconds)
//
// Every field is length-prefixed, so no shift of bytes between fields
// yields the same message.
func pendingDeleteMessage(group, namespace, pendingID string, expiresUnix int64) []byte {
	msg := make([]byte, 0, len(pendingDeleteTag)+3*4+len(group)+len(namespace)+len(pendingID)+8)
	msg = append(msg, pendingDeleteTag...)
	for _, field := range []string{group, namespace, pendingID} {
		msg = binary.BigEndian.AppendUint32(msg, uint32(len(field)))
		msg = append(msg, field...)
	}

	return binary.BigEndian.AppendUint64(msg, uint64(expiresUnix))
}

// SignPendingDelete signs (group, namespace, pendingID, expiresUnix)
// through the vault port and answers base64url(signature), the encoding
// tickets use. The expiry is the freshness binding: the directory re-signs
// every entry on every settings answer with a short expiry, so a replayed
// entry cannot outlive the namespace incarnation it was issued for and
// delete a later namespace of the same name.
func SignPendingDelete(ctx context.Context, s Signer, group, namespace, pendingID string, expiresUnix int64) (string, error) {
	sig, err := s.Sign(ctx, pendingDeleteMessage(group, namespace, pendingID, expiresUnix))
	if err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString(sig), nil
}

// VerifyPendingDelete reports whether sig is the directory's signature
// over exactly (group, namespace, pendingID, expiresUnix). It checks the
// signature only; whether expiresUnix has passed is the caller's check,
// against its own clock. A nil or wrong-sized key verifies nothing: a
// member with no key applies no pending delete.
func VerifyPendingDelete(pub ed25519.PublicKey, group, namespace, pendingID string, expiresUnix int64, sig string) bool {
	if len(pub) != ed25519.PublicKeySize {
		return false
	}

	raw, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return false
	}

	return ed25519.Verify(pub, pendingDeleteMessage(group, namespace, pendingID, expiresUnix), raw)
}
