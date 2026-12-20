package share

import (
	"encoding/hex"
	"fmt"
	"io"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
)

// The secrets of a share (ADR-0051 item 5). Each is drawn from the reader
// given - crypto/rand.Reader outside the tests - returned once and never
// kept: a share and a code request hold only their hashes.

// OTPAlphabet is the alphabet of one-time passwords: Crockford's base32 in
// upper case, the digits and the letters without I, L, O and U, so that
// nothing in it reads as something else.
const OTPAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// Shape of the secrets.
const (
	// OTPSymbols is the length of a one-time password, without its
	// dashes: 20 symbols of 5 bits, 100 bits.
	OTPSymbols = 20
	// OTPGroup is how many symbols are written between two dashes.
	OTPGroup = 5
	// CodeDigits is the length of a security code.
	CodeDigits = 8
	// TokenBytes is the number of random bytes of a link's token and of a
	// download ticket; they are written in hexadecimal.
	TokenBytes = 32
)

// NewOTP returns a one-time password: OTPSymbols symbols of OTPAlphabet
// drawn from random, written in groups of OTPGroup joined by dashes, as
// "7K2QD-M9X4P-HB6RT-1VZ8C". It is the package's password exactly as
// written, dashes included. A byte gives a symbol by its top five bits: 256
// is a multiple of 32, so every symbol is as likely as every other and no
// byte is rejected.
func NewOTP(random io.Reader) (string, error) {
	raw := make([]byte, OTPSymbols)
	if _, err := io.ReadFull(random, raw); err != nil {
		return "", fmt.Errorf("share.NewOTP: %w", err)
	}
	symbols := make([]byte, OTPSymbols)
	for i, b := range raw {
		symbols[i] = OTPAlphabet[b>>3]
	}
	clear(raw)
	return groupOTP(symbols), nil
}

// groupOTP writes OTPSymbols symbols in their groups.
func groupOTP(symbols []byte) string {
	var b strings.Builder
	for i, c := range symbols {
		if i > 0 && i%OTPGroup == 0 {
			b.WriteByte('-')
		}
		b.WriteByte(c)
	}
	return b.String()
}

// NormaliseOTP returns a one-time password as typed in the form NewOTP
// writes it: any case, with or without its dashes and spaces, and with the
// letters Crockford's base32 reads as digits (I and L as 1, O as 0). Any
// other character, or a length other than OTPSymbols, is refused with
// domain.ErrInvalidArgument; the error does not repeat the input.
func NormaliseOTP(typed string) (string, error) {
	symbols := make([]byte, 0, OTPSymbols)
	for i := 0; i < len(typed); i++ {
		c := typed[i]
		switch {
		case c == '-' || c == ' ':
			continue
		case c >= 'a' && c <= 'z':
			c -= 'a' - 'A'
		}
		switch c {
		case 'I', 'L':
			c = '1'
		case 'O':
			c = '0'
		}
		if strings.IndexByte(OTPAlphabet, c) < 0 || len(symbols) == OTPSymbols {
			return "", fmt.Errorf("%w: a one-time password is %d letters and digits", domain.ErrInvalidArgument, OTPSymbols)
		}
		symbols = append(symbols, c)
	}
	if len(symbols) != OTPSymbols {
		return "", fmt.Errorf("%w: a one-time password is %d letters and digits", domain.ErrInvalidArgument, OTPSymbols)
	}
	return groupOTP(symbols), nil
}

// NewCode returns a security code: CodeDigits decimal digits drawn from
// random. A byte of 250 or more is rejected, so that each digit is as
// likely as every other.
func NewCode(random io.Reader) (string, error) {
	code := make([]byte, 0, CodeDigits)
	var b [1]byte
	for len(code) < CodeDigits {
		if _, err := io.ReadFull(random, b[:]); err != nil {
			return "", fmt.Errorf("share.NewCode: %w", err)
		}
		if b[0] < 250 {
			code = append(code, '0'+b[0]%10)
		}
	}
	return string(code), nil
}

// ValidateCode reports whether code is CodeDigits decimal digits.
func ValidateCode(code string) error {
	if len(code) != CodeDigits || strings.Trim(code, "0123456789") != "" {
		return fmt.Errorf("%w: a security code is %d digits", domain.ErrInvalidArgument, CodeDigits)
	}
	return nil
}

// NewToken returns a link's token or a download ticket: TokenBytes random
// bytes in lower-case hexadecimal.
func NewToken(random io.Reader) (string, error) {
	raw := make([]byte, TokenBytes)
	if _, err := io.ReadFull(random, raw); err != nil {
		return "", fmt.Errorf("share.NewToken: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

// ValidateToken reports whether token is the lower-case hexadecimal of
// TokenBytes bytes.
func ValidateToken(token string) error {
	if len(token) != 2*TokenBytes || strings.Trim(token, "0123456789abcdef") != "" {
		return fmt.Errorf("%w: a token is %d hexadecimal characters", domain.ErrInvalidArgument, 2*TokenBytes)
	}
	return nil
}

// MaskEmail returns an address as the sender is shown the one their code
// goes to: its first character, three stars and its domain, as
// "a***@example.com". What is not an address is "***".
func MaskEmail(address string) string {
	local, host, found := strings.Cut(address, "@")
	if !found || local == "" || host == "" || strings.Contains(host, "@") {
		return "***"
	}
	if local[0] < 0x21 || local[0] > 0x7e {
		return "***@" + host
	}
	return local[:1] + "***@" + host
}
