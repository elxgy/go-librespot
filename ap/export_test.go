//go:build test_unit

package ap

import "crypto/rsa"

func SetServerSigPubKeyForTest(pub *rsa.PublicKey) func() {
	prev := serverSigPubKey
	serverSigPubKey = pub
	return func() { serverSigPubKey = prev }
}
