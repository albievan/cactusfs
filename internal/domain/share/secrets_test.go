package share

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain"
)

// TestOTPAlphabetAndLength: a one-time password is 20 symbols of
// Crockford's alphabet in four groups of five; every symbol of the
// alphabet is drawn, and a reader that fails is an error.
func TestOTPAlphabetAndLength(t *testing.T) {
	t.Parallel()
	if len(OTPAlphabet) != 32 || strings.ContainsAny(OTPAlphabet, "ILOU") {
		t.Fatalf("the alphabet %q is not Crockford's", OTPAlphabet)
	}
	seen := map[rune]bool{}
	for range 200 {
		otp, err := NewOTP(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		groups := strings.Split(otp, "-")
		if len(otp) != 23 || len(groups) != 4 {
			t.Fatalf("%q is not four groups of five", otp)
		}
		for _, g := range groups {
			if len(g) != OTPGroup || strings.Trim(g, OTPAlphabet) != "" {
				t.Fatalf("%q has a group %q outside the alphabet", otp, g)
			}
		}
		for _, r := range strings.ReplaceAll(otp, "-", "") {
			seen[r] = true
		}
		if normal, err := NormaliseOTP(otp); err != nil || normal != otp {
			t.Fatalf("NormaliseOTP(%q) = %q, %v", otp, normal, err)
		}
	}
	if len(seen) != 32 {
		t.Errorf("4000 symbols drew %d of the 32", len(seen))
	}
	// Each byte gives the symbol of its top five bits.
	otp, err := NewOTP(bytes.NewReader([]byte{0x00, 0x08, 0xf8, 0xff, 0x50, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}))
	if err != nil || otp != "01ZZA-00000-00000-00000" {
		t.Errorf("NewOTP of known bytes = %q, %v", otp, err)
	}
	if _, err := NewOTP(bytes.NewReader(make([]byte, 19))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("NewOTP of a short reader = %v", err)
	}
}

// TestNormaliseOTP: case, dashes and spaces do not matter; I, L and O
// read as 1, 1 and 0; anything else, or another length, is refused.
func TestNormaliseOTP(t *testing.T) {
	t.Parallel()
	const want = "7K2QD-M9X4P-HB6RT-1VZ80"
	for _, typed := range []string{
		"7K2QD-M9X4P-HB6RT-1VZ80", "7k2qd-m9x4p-hb6rt-1vz80", "7K2QDM9X4PHB6RT1VZ80", "7K2QD M9X4P HB6RT 1VZ80",
		"7K2QD-M9X4P-HB6RT-IVZ8O", "7K2QD-M9X4P-HB6RT-lVZ8o", " 7K2QD--M9X4P-HB6RT-1VZ80 ",
	} {
		if got, err := NormaliseOTP(typed); err != nil || got != want {
			t.Errorf("NormaliseOTP(%q) = %q, %v", typed, got, err)
		}
	}
	for _, typed := range []string{
		"", "7K2QD-M9X4P-HB6RT-1VZ8", "7K2QD-M9X4P-HB6RT-1VZ800", "7K2QD-M9X4P-HB6RT-1VZ8U", "7K2QD-M9X4P-HB6RT-1VZ8!",
		"7K2QD_M9X4P_HB6RT_1VZ80", "7K2QD-M9X4P-HB6RT-1VZ8É", strings.Repeat("A", 1000),
	} {
		got, err := NormaliseOTP(typed)
		if !errors.Is(err, domain.ErrInvalidArgument) || got != "" {
			t.Errorf("NormaliseOTP(%q) = %q, %v", typed, got, err)
		}
		if err != nil && typed != "" && strings.Contains(err.Error(), typed) {
			t.Errorf("the refusal repeats the input: %v", err)
		}
	}
}

// TestCodesAndTokens: a code is 8 digits, each drawn without bias; a
// token is 64 hexadecimal characters.
func TestCodesAndTokens(t *testing.T) {
	t.Parallel()
	counts := make([]int, 10)
	for range 500 {
		code, err := NewCode(rand.Reader)
		if err != nil || ValidateCode(code) != nil {
			t.Fatalf("NewCode = %q, %v", code, err)
		}
		for _, c := range code {
			counts[c-'0']++
		}
	}
	for digit, n := range counts {
		if n < 250 || n > 550 {
			t.Errorf("digit %d drawn %d times of 4000", digit, n)
		}
	}
	// Bytes of 250 and more are rejected; the others give their last digit.
	code, err := NewCode(bytes.NewReader([]byte{250, 255, 9, 19, 249, 0, 1, 2, 3, 4, 5}))
	if err != nil || code != "99901234" {
		t.Errorf("NewCode of known bytes = %q, %v", code, err)
	}
	if _, err := NewCode(bytes.NewReader([]byte{1, 2})); err == nil {
		t.Error("NewCode of a short reader succeeded")
	}
	for _, bad := range []string{"", "1234567", "123456789", "1234567a", "１２３４５６７８"} {
		if !errors.Is(ValidateCode(bad), domain.ErrInvalidArgument) {
			t.Errorf("ValidateCode(%q) passed", bad)
		}
	}

	token, err := NewToken(rand.Reader)
	if err != nil || ValidateToken(token) != nil {
		t.Fatalf("NewToken = %q, %v", token, err)
	}
	other, _ := NewToken(rand.Reader)
	if token == other {
		t.Error("two tokens are the same")
	}
	if _, err := NewToken(bytes.NewReader(make([]byte, 31))); err == nil {
		t.Error("NewToken of a short reader succeeded")
	}
	for _, bad := range []string{"", strings.Repeat("a", 63), strings.Repeat("A", 64), strings.Repeat("g", 64), strings.Repeat("a", 65)} {
		if !errors.Is(ValidateToken(bad), domain.ErrInvalidArgument) {
			t.Errorf("ValidateToken(%q) passed", bad)
		}
	}
}

// TestMaskEmail: the sender sees the first character and the domain.
func TestMaskEmail(t *testing.T) {
	t.Parallel()
	for address, want := range map[string]string{
		"alice@example.com": "a***@example.com",
		"a@example.com":     "a***@example.com",
		"\x01x@example.com": "***@example.com",
		"no-at-sign":        "***",
		"@example.com":      "***",
		"alice@":            "***",
		"a@b@c":             "***",
		"":                  "***",
	} {
		if got := MaskEmail(address); got != want {
			t.Errorf("MaskEmail(%q) = %q, want %q", address, got, want)
		}
	}
}

// FuzzNormaliseOTP: whatever is typed, the result is a password NewOTP
// could have written, or a refusal; and normalising it again changes
// nothing.
func FuzzNormaliseOTP(f *testing.F) {
	f.Add("7K2QD-M9X4P-HB6RT-1VZ80")
	f.Add("7k2qd m9x4p hb6rt ivz8o")
	f.Add("")
	f.Add("UUUUU-UUUUU-UUUUU-UUUUU")
	f.Fuzz(func(t *testing.T, typed string) {
		got, err := NormaliseOTP(typed)
		if err != nil {
			if !errors.Is(err, domain.ErrInvalidArgument) || got != "" {
				t.Fatalf("NormaliseOTP(%q) = %q, %v", typed, got, err)
			}
			return
		}
		if len(got) != 23 || strings.Trim(strings.ReplaceAll(got, "-", ""), OTPAlphabet) != "" {
			t.Fatalf("NormaliseOTP(%q) = %q, not of NewOTP's shape", typed, got)
		}
		if again, err := NormaliseOTP(got); err != nil || again != got {
			t.Fatalf("normalising %q again gives %q, %v", got, again, err)
		}
	})
}
