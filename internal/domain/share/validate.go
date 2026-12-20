package share

import (
	"fmt"

	"github.com/albievan/cactusfs/internal/domain"
)

// MaxIDBytes is the longest ID of a share or a code request.
const MaxIDBytes = 64

// ValidateNew reports whether a share can be recorded as made: of this
// record version, with an ID, a sender, an object version, an entry name, a
// destination and both secrets' hashes, preparing, and holding none of what
// later transitions record. A store checks it before it keeps a new share.
func (s Share) ValidateNew() error {
	switch {
	case s.Version != RecordVersion:
		return fmt.Errorf("%w: a share is of record version %d", domain.ErrInvalidArgument, RecordVersion)
	case s.ID == "" || len(s.ID) > MaxIDBytes || s.SenderUser == "" || s.SenderUserCreatedAt.IsZero() || s.DestinationEmail == "" || s.ArchiveName == "":
		return fmt.Errorf("%w: a share has an ID, a sender with the time they were made, a destination and an entry name", domain.ErrInvalidArgument)
	case s.Object.Bucket == "" || s.Object.Key == "" || s.Object.VersionID == "":
		return fmt.Errorf("%w: a share names a bucket, a key and a version", domain.ErrInvalidArgument)
	case s.OTPHash == "" || s.TokenHash == "":
		return fmt.Errorf("%w: a share keeps the hashes of its password and its token", domain.ErrInvalidArgument)
	case s.Status != StatusPreparing || s.OTPFailures != 0 || s.Lease != (Claim{}) || !s.SentAt.IsZero() ||
		!s.ExpiresAt.IsZero() || !s.DownloadedAt.IsZero() || !s.EndedAt.IsZero() || s.RecipientIP.IsValid() || s.VoidReason != "":
		return fmt.Errorf("%w: a new share is preparing, and nothing has happened to it", domain.ErrInvalidArgument)
	case !s.CreatedAt.IsZero() || !s.BuildBy.IsZero() || !s.Extent.DataID.IsZero() || len(s.Extent.Layout.Shards) != 0 || s.Extent.Layout.StoredSize != 0 ||
		s.Encryption.Scheme != "" || len(s.Encryption.WrappedKey) != 0 || s.Encryption.KMSKeyID != "" || s.ArchiveSize != 0:
		return fmt.Errorf("%w: a new share has no time of its making and no package: the store gives the one, share.pack the other", domain.ErrInvalidArgument)
	case s.Size < 0:
		return fmt.Errorf("%w: a size is not negative", domain.ErrInvalidArgument)
	}
	return nil
}

// ValidateNew reports whether a code request can be recorded as issued: of
// this record version, with an ID, a user, a pinned object version and the
// code's hash, pending and without failures.
func (c CodeRequest) ValidateNew() error {
	switch {
	case c.Version != RecordVersion:
		return fmt.Errorf("%w: a code request is of record version %d", domain.ErrInvalidArgument, RecordVersion)
	case c.ID == "" || len(c.ID) > MaxIDBytes || c.User == "" || c.CodeHash == "":
		return fmt.Errorf("%w: a code request has an ID, a user and the code's hash", domain.ErrInvalidArgument)
	case c.Object.Bucket == "" || c.Object.Key == "" || c.Object.VersionID == "":
		return fmt.Errorf("%w: a code is issued for a bucket, a key and a version", domain.ErrInvalidArgument)
	case c.State != CodePending || c.Failures != 0:
		return fmt.Errorf("%w: a new code request is pending, without failures", domain.ErrInvalidArgument)
	}
	return nil
}
