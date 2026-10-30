package deploy

import (
	"strings"

	"filees/pkg/sshbootstrap"

	"golang.org/x/crypto/ssh"
)

const BootstrapKeyFingerprint = "SHA256:bzvYvm/6M/4I4rIhK4xi2F3QSIyDebjeaSxSHo1A3NQ"

func BootstrapSigner() (ssh.Signer, error) {
	return sshbootstrap.Signer()
}

func BootstrapAuthorizedKey() (string, error) {
	signer, err := BootstrapSigner()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), nil
}
