// Package sshbootstrap holds the compiled key of the onboarding account, for the
// desktop and the phone alike. It stays a leaf: the phone must not depend on the
// desktop's deployment package to reach the same door.
package sshbootstrap

import (
	"crypto/ed25519"
	"encoding/hex"
	"fmt"

	"golang.org/x/crypto/ssh"
)

// The bootstrap key is deliberately a compiled protocol capability, not a
// secret or an installation identity. Possession permits only submission of
// an onboarding request to the forced-command account. The ticket and mailbox
// control remain the actual authorization boundaries.
const seedHex = "7b63ed98c0289c927fd27d391a9f85dd0f07ab142ca003fb241b12d77dbe2884"

func Signer() (ssh.Signer, error) {
	seed, err := hex.DecodeString(seedHex)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("invalid compiled bootstrap key seed")
	}
	return ssh.NewSignerFromKey(ed25519.NewKeyFromSeed(seed))
}
