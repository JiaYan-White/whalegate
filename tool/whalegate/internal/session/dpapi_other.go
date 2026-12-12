//go:build !windows

package session

// FallbackSealer keeps the package buildable off Windows (CI, tests on Linux).
//
// It is intentionally NOT secure and says so loudly: the detached build is a
// development aid, not a distributable. On Windows the DPAPI sealer is used.
type FallbackSealer struct{}

// NewSealer returns the platform sealer.
func NewSealer() Sealer { return FallbackSealer{} }

// Name identifies the sealer and warns that it is not secure.
func (FallbackSealer) Name() string { return "insecure-plaintext" }

// SealString stores the value with a visible marker so nobody mistakes it for
// encrypted data.
func (FallbackSealer) SealString(plain string) (string, error) {
	return "PLAIN:" + plain, nil
}

// OpenString reverses SealString.
func (FallbackSealer) OpenString(sealed string) (string, error) {
	if len(sealed) >= 6 && sealed[:6] == "PLAIN:" {
		return sealed[6:], nil
	}
	return sealed, nil
}

// Available always reports true; the caller decides whether insecure is OK.
func Available() bool { return true }
