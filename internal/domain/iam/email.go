package iam

import (
	"fmt"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
)

// MaxEmailLength is the longest address of a user (RFC 5321's limit of a
// path).
const MaxEmailLength = 254

// ValidateEmail reports whether an address can be a user's (PLAN Goal W,
// ADR-0036): at most 254 characters, one "@" with a local part of 1 to 64
// and a domain of at least one dot between labels, printable ASCII only, and
// none of the characters that would let it be more than one address or a
// header of its own - no space, CR, LF, quote, comma, semicolon, colon,
// angle bracket, parenthesis, square bracket or backslash. It is stricter
// than RFC 5322 on purpose: the address goes into a header of a message.
func ValidateEmail(address string) error {
	if address == "" || len(address) > MaxEmailLength {
		return fmt.Errorf("%w: an email address is 1 to %d characters", domain.ErrInvalidArgument, MaxEmailLength)
	}
	for i := 0; i < len(address); i++ {
		c := address[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte(`"(),:;<>[\]`, c) >= 0 {
			return fmt.Errorf("%w: an email address is printable ASCII without spaces, quotes, commas, semicolons, colons, brackets or backslashes", domain.ErrInvalidArgument)
		}
	}
	local, host, found := strings.Cut(address, "@")
	if !found || strings.Contains(host, "@") {
		return fmt.Errorf("%w: an email address has one @", domain.ErrInvalidArgument)
	}
	if local == "" || len(local) > 64 {
		return fmt.Errorf("%w: the part of an email address before the @ is 1 to 64 characters", domain.ErrInvalidArgument)
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return fmt.Errorf("%w: the domain of an email address has a dot", domain.ErrInvalidArgument)
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return fmt.Errorf("%w: the domain of an email address is labels of 1 to 63 characters between dots", domain.ErrInvalidArgument)
		}
	}
	return nil
}

// SameEmail reports whether two addresses are one, as a request names a
// user by address: without regard to case.
func SameEmail(a, b string) bool {
	return a != "" && strings.EqualFold(a, b)
}
