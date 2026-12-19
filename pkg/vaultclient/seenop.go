package vaultclient

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

// SeenOpDomain is the hybridsig domain of KyIdentity's record operations (KyIdentity
// docs/SEEN-HEADS.md, "Signed operations"): appends, pins, unlinks, rotation and reset.
const SeenOpDomain = "kydrive-seen-heads-op-v1"

var errSeenOp = errors.New("invalid record operation")

// SeenOpMessage is the signed message of one record operation: the domain, the operation,
// origin, sub, generation and its fields, joined by "|". No part may be empty or hold "|",
// CR or LF.
func SeenOpMessage(op, origin, sub string, generation int64, fields ...string) ([]byte, error) {
	if generation < 0 {
		return nil, errSeenOp
	}
	parts := append([]string{SeenOpDomain, op, origin, sub, strconv.FormatInt(generation, 10)}, fields...)
	for _, p := range parts {
		if p == "" || strings.ContainsAny(p, "|\r\n") {
			return nil, errSeenOp
		}
	}
	return []byte(strings.Join(parts, "|")), nil
}

// SeenResetOp signs the record reset that keeps id's key (KyIdentity docs/SEEN-HEADS.md,
// "Reset"): "reset" at generation (the served generation plus one) over the key's own
// fingerprint. It returns the raw public key and the signature. The fingerprint is always this
// key's, so the signature proves the reset keeps a key this device holds; KyIdentity's reset
// page submits it only under the owner's own KyIdentity session and step-up.
func SeenResetOp(id *Identity, origin, sub string, generation int64) (key, signature []byte, err error) {
	if id == nil || generation < 1 {
		return nil, nil, errSeenOp
	}
	key = id.signing.Public().Bytes()
	sum := sha256.Sum256(key)
	msg, err := SeenOpMessage("reset", origin, sub, generation, hex.EncodeToString(sum[:]))
	if err != nil {
		return nil, nil, err
	}
	signature, err = id.signing.Sign(SeenOpDomain, msg)
	return key, signature, err
}
