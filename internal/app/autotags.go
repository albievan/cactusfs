package app

import (
	"bytes"
	"errors"
	"io"
	"maps"

	"github.com/albievan/cactusfs/internal/domain/filetype"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
)

// Automatic tags (ADR-0054). An upload through the management API's
// putObject is given up to four tags by the store itself - the path its
// client gave, the file name that path ends with (PLAN Goal BS), the
// client's address as the listener decided it, and what its first bytes
// are - beside the client's own, which may then be at most six. No client
// sets, replaces or removes one: their keys are refused on every path
// (object.RefuseAutomaticTags), a change of the tag set keeps them, and a
// copy carries them as lineage. The bucket's tag rules judge them apart
// (bucket.TagRules.Keep and Check). An S3 upload is given none, unless the
// bucket's tag rules have S3OriginalFilename on: then it gets
// original_filename, the key's file name, where its client's own tags
// leave room (admitTags, ADR-0054 item 12).

// withAutomaticTags reads the head of an upload's body - at most
// filetype.HeadSize bytes, after the upload was authorized - and returns
// the body whole again, the head in front of the rest, so that what is
// stored and its entity tag are what the client sent; and the client's own
// tags with the automatic tags beside them. More than object.MaxObjectTags
// in all is refused in words that say how many may be the client's own.
// A body that cannot be read is not refused here: the error is handed on
// to the write path, after the head, as the body would have given it.
func withAutomaticTags(principal iam.Principal, in PutInput, own map[string]string) (io.Reader, map[string]string, error) {
	head, body := uploadHead(in.Body)
	size := in.Size
	if len(head) < filetype.HeadSize {
		// The whole body is the head, or the body failed within it -
		// which the write path then reports.
		size = int64(len(head))
	}
	automatic := map[string]string{
		object.TagFileType: string(filetype.Of(in.ContentType, in.Key, size, head)),
	}
	if path, ok := object.OriginalPathTag(in.Automatic.OriginalPath); ok {
		automatic[object.TagOriginalFilepath] = path
	}
	// The name is the path's own last segment, not that of the tag above,
	// which a long path loses its front to; without a path, or of one that
	// names no file, it is the key's (Albie, 2026-12-24, PLAN BS.8: every
	// upload of the management API shows its file name).
	if name, ok := object.OriginalFilenameTag(in.Automatic.OriginalPath); ok {
		automatic[object.TagOriginalFilename] = name
	} else if name, ok := object.KeyFilenameTag(in.Key); ok {
		automatic[object.TagOriginalFilename] = name
	}
	if addr, ok := object.ClientIPTag(principal.Session.SourceIP); ok {
		automatic[object.TagOriginalClientUploadIP] = addr
	}
	if err := object.CheckTagRoom(len(own), len(automatic)); err != nil {
		return body, nil, err
	}
	tags := make(map[string]string, len(own)+len(automatic))
	maps.Copy(tags, own)
	maps.Copy(tags, automatic)
	return body, tags, nil
}

// uploadHead reads at most filetype.HeadSize bytes of body and returns them,
// and a reader of the whole body: the head, then the rest. An error of the
// body other than its end is given by the reader after the head, as body
// would have given it.
func uploadHead(body io.Reader) ([]byte, io.Reader) {
	if body == nil {
		return nil, bytes.NewReader(nil)
	}
	head := make([]byte, filetype.HeadSize)
	n := 0
	var err error
	for n < len(head) && err == nil {
		var read int
		read, err = body.Read(head[n:])
		n += read
	}
	head = head[:n]
	switch {
	case err == nil:
		// The head is full: the rest follows.
		return head, io.MultiReader(bytes.NewReader(head), body)
	case errors.Is(err, io.EOF):
		return head, bytes.NewReader(head)
	default:
		return head, io.MultiReader(bytes.NewReader(head), failedReader{err})
	}
}

// failedReader gives an error, always.
type failedReader struct{ err error }

// Read implements io.Reader.
func (f failedReader) Read([]byte) (int, error) { return 0, f.err }

// keepAutomatic returns the tags a client gives a version in place of those
// it has, with the automatic tags the version has kept beside them
// (ADR-0054): a change of the tag set never replaces or removes one, and an
// automatic key of a client's own from before the keys were reserved is
// kept as theirs are. More than object.MaxObjectTags in all is refused in
// words.
func keepAutomatic(had, given map[string]string) (map[string]string, error) {
	automatic := object.AutomaticTagsOf(had)
	if len(automatic) == 0 {
		return given, nil
	}
	if err := object.CheckTagRoom(len(given), len(automatic)); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(given)+len(automatic))
	maps.Copy(out, given)
	maps.Copy(out, automatic)
	return out, nil
}
