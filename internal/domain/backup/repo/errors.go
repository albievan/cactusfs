package repo

import (
	"fmt"

	"github.com/albievan/cactusfs/internal/domain"
)

// The errors of the repository format. Each wraps the domain sentinel an
// inbound adapter already maps; they are declared here rather than in
// internal/domain/errors.go until an adapter has to tell them apart.
var (
	// ErrCorrupt is an object of the repository that failed verification:
	// a wrong hash, size, MAC or authentication tag, an ID that does not
	// match its plaintext, or bytes that do not decode. Nothing of it is
	// ever returned.
	ErrCorrupt = fmt.Errorf("%w: backup repository", domain.ErrIntegrity)
	// ErrRolledBack is a chain of manifests whose newest is not the one the
	// deployment recorded: the destination lost or replaced a backup.
	ErrRolledBack = fmt.Errorf("%w: the newest backup is not the one recorded", domain.ErrIntegrity)
	// ErrFormat is a repository, or an object of one, of a format this
	// release does not read.
	ErrFormat = fmt.Errorf("%w: backup repository", domain.ErrUnsupportedFormat)
	// ErrWrongKey is a key slot that the key given does not open: a wrong
	// recovery key, or a data key of another repository.
	ErrWrongKey = fmt.Errorf("%w: the key does not open the repository", domain.ErrKeyUnavailable)
	// ErrInvalid is something to be written that breaks the format's rules.
	ErrInvalid = fmt.Errorf("%w: backup repository", domain.ErrInvalidArgument)
)

func corrupt(what string) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, what)
}

func invalid(what string) error {
	return fmt.Errorf("%w: %s", ErrInvalid, what)
}
