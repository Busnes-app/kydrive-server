package vaultclient

import (
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

func TestRecoveryKeyText(t *testing.T) {
	t.Parallel()
	key, err := GenerateRecoveryKey()
	if err != nil {
		t.Fatal(err)
	}
	text := key.String()
	typed := strings.ToLower(text[:20]) + "\n  " + strings.ToLower(text[20:40]) + " " + strings.ToLower(text[40:])
	parsed, err := ParseRecoveryKey(typed)
	if err != nil || parsed.PublicKey().fingerprint() != key.PublicKey().fingerprint() {
		t.Fatalf("typed recovery key did not parse to the same key: %v", err)
	}
	swap := "Q"
	if strings.HasSuffix(text, swap) {
		swap = "P"
	}
	broken := text[:len(text)-1] + swap // bech32's checksum catches one wrong character
	if _, err := ParseRecoveryKey(broken); err == nil {
		t.Fatal("a mistyped recovery key parsed")
	}
}

func TestRecoveryChainRefusals(t *testing.T) {
	t.Parallel()
	org, user := uuid.NewString(), "usr_chain"
	first, _ := GenerateIdentity()
	second, _ := GenerateIdentity()
	recovery, _ := GenerateRecoveryKey()
	other, _ := GenerateRecoveryKey()
	register, err := RegisterRecovery(org, user, first, recovery)
	if err != nil {
		t.Fatal(err)
	}
	replace, err := ReplaceIdentity(register.Record, recovery, second)
	if err != nil {
		t.Fatal(err)
	}
	from := MemberPin{User: user, Fingerprint: first.PublicKey().Fingerprint()}
	if got, err := VerifyRecoveryChain([]RecoveryRecord{register.Record, replace.Record}, from); err != nil || got.Fingerprint() != second.PublicKey().Fingerprint() {
		t.Fatalf("valid chain: %v", err)
	}
	if opened, err := OpenRecovery(replace, recovery); err != nil || opened.PublicKey().Fingerprint() != second.PublicKey().Fingerprint() {
		t.Fatalf("replacement copy: %v", err)
	}
	forged, _ := ReplaceIdentity(register.Record, other, second)
	tampered := replace.Record
	tampered.Key = register.Record.Key
	for name, chain := range map[string][]RecoveryRecord{
		"another recovery key": {register.Record, forged.Record},
		"tampered":             {register.Record, tampered},
		"no registration":      {replace.Record},
		"reordered":            {replace.Record, register.Record},
	} {
		if _, err := VerifyRecoveryChain(chain, from); err == nil {
			t.Errorf("%s: chain verified", name)
		}
	}
	if _, err := VerifyRecoveryChain([]RecoveryRecord{register.Record, replace.Record}, MemberPin{User: "usr_other", Fingerprint: from.Fingerprint}); err == nil {
		t.Error("chain verified for another account")
	}
}

// Anyone can seal an identity to the public recovery recipient, the server included. Only a
// record the recovery key itself signed may hand that identity back.
func TestOpenRecoveryRefusesAServerSealedCopy(t *testing.T) {
	t.Parallel()
	victim, _ := GenerateRecoveryKey()
	attacker, _ := GenerateRecoveryKey()
	planted, _ := GenerateIdentity()
	forger := &RecoveryKey{member: victim.member, signing: attacker.signing}
	up, err := RegisterRecovery(uuid.NewString(), "usr_victim", planted, forger)
	if err != nil {
		t.Fatal(err)
	}
	up.Record.Recovery = vault.Key(victim.PublicKey())
	if _, err := OpenRecovery(up, victim); err == nil {
		t.Fatal("opened a copy the recovery key never signed")
	}
}

// DB-M2: a member reads an account's chain from its pin's era. Every link after the pin is
// still checked, so a server that shortens the read can drop or forge nothing after it.
func TestEraScopedRecoveryChain(t *testing.T) {
	t.Parallel()
	org, user := uuid.NewString(), "usr_era"
	ids := []*Identity{must(GenerateIdentity()), must(GenerateIdentity()), must(GenerateIdentity())}
	r1, r2, attacker := must(GenerateRecoveryKey()), must(GenerateRecoveryKey()), must(GenerateRecoveryKey())
	chain := []RecoveryRecord{must(RegisterRecovery(org, user, ids[0], r1)).Record}
	add := func(up RecoveryUpload, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		chain = append(chain, up.Record)
	}
	head := func() RecoveryRecord { return chain[len(chain)-1] }
	add(ReplaceIdentity(head(), r1, ids[1]))    // 2: era of ids[1] starts
	add(RotateRecovery(head(), ids[1], r1, r2)) // 3
	add(RotateRecovery(head(), ids[1], r2, r1)) // 4
	add(ReplaceIdentity(head(), r1, ids[2]))    // 5: era of ids[2]
	add(RotateRecovery(head(), ids[2], r1, r2)) // 6
	pinned := MemberPin{User: user, Fingerprint: ids[1].PublicKey().Fingerprint()}
	end := ids[2].PublicKey().Fingerprint()

	for name, from := range map[string]int{"era start": 1, "later in the era": 3, "registration": 0} {
		if got, err := VerifyRecoveryChain(chain[from:], pinned); err != nil || got.Fingerprint() != end {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A forged start: the pinned key's record re-pointed at the attacker's recovery key. Only
	// the pinned key can sign its records, so the start cannot hand authority to another key.
	start := chain[1]
	start.Recovery = vault.Key(attacker.PublicKey())
	start = must(start.Sign(attacker.signing, attacker.signing, nil))
	stolen := must(GenerateIdentity())
	takeover := must(ReplaceIdentity(start, attacker, stolen)).Record
	// A forged link after the pin: a replacement the era's recovery key did not authorise.
	forged := must(ReplaceIdentity(chain[3], attacker, stolen)).Record
	tampered := chain[4]
	tampered.Key = vault.Key(stolen.PublicKey())
	// Its hash covers an authority of any length, but nobody made one of this.
	bare := chain[1]
	bare.Authority = nil
	for name, read := range map[string][]RecoveryRecord{
		"a start without an authority":   {bare},
		"a record after the pin omitted": {chain[1], chain[2], chain[4], chain[5]},
		"the last replacement omitted":   {chain[1], chain[2], chain[3], chain[5]},
		"a forged replacement":           {chain[1], chain[2], chain[3], forged},
		"a tampered replacement":         {chain[1], chain[2], chain[3], tampered},
		"a forged start":                 {start, takeover},
		"a start after the pin":          chain[4:],
		"another account's chain":        must(otherChain(t)),
	} {
		if _, err := VerifyRecoveryChain(read, pinned); err == nil {
			t.Errorf("%s: chain verified", name)
		}
	}
	// Vault histories read chains the same way.
	if verifyChain(chain[1:], org, user) != nil || verifyChain(chain[1:], uuid.NewString(), user) == nil || verifyChain([]RecoveryRecord{start, takeover}, org, user) == nil {
		t.Error("verifyChain did not check an era-scoped read")
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func otherChain(t *testing.T) ([]RecoveryRecord, error) {
	id, r := must(GenerateIdentity()), must(GenerateRecoveryKey())
	up, err := RegisterRecovery(uuid.NewString(), "usr_someone", id, r)
	return []RecoveryRecord{up.Record}, err
}
