package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/iam"
	"github.com/albievan/cactusfs/internal/domain/object"
	"github.com/albievan/cactusfs/internal/domain/preview"
	"github.com/albievan/cactusfs/internal/ports"
)

// The bounds of previews (ADR-0028).
const (
	// DefaultPreviewMaxSize is the largest object previewed when the
	// deployment says nothing else; MinPreviewMaxSize and
	// MaxPreviewMaxSize bound what it may say.
	DefaultPreviewMaxSize = 32 << 20
	MinPreviewMaxSize     = 1 << 20
	MaxPreviewMaxSize     = 256 << 20
	// PreviewTextSize is how much of text, CSV and JSON a preview shows:
	// their beginning, whatever their size.
	PreviewTextSize = 1 << 20
	// PreviewsPerPrincipal and PreviewsPerNode are how many previews are
	// read at once, for one caller and on one node.
	PreviewsPerPrincipal = 2
	PreviewsPerNode      = 16
)

// previewLimiter counts the previews being read on this node, by who reads
// them.
type previewLimiter struct {
	mu      sync.Mutex
	running map[string]int
	total   int
}

// admit lets a preview begin, or says that there are too many. The
// returned function ends it; calling it more than once ends it once.
func (l *previewLimiter) admit(actor string) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running[actor] >= PreviewsPerPrincipal {
		return nil, fmt.Errorf("%w: %d previews of yours are still being read", domain.ErrTooManyRequests, PreviewsPerPrincipal)
	}
	if l.total >= PreviewsPerNode {
		return nil, fmt.Errorf("%w: this node is reading as many previews as it reads at once", domain.ErrTooManyRequests)
	}
	if l.running == nil {
		l.running = map[string]int{}
	}
	l.running[actor]++
	l.total++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.running[actor]--; l.running[actor] <= 0 {
				delete(l.running, actor)
			}
			l.total--
		})
	}, nil
}

// PreviewInput names the object version to preview.
type PreviewInput struct {
	Bucket string
	Key    string
	// VersionID names the version as clients name one - "null", or the ID
	// of a version; empty is the current version.
	VersionID string
}

// PreviewOutput is a preview being read.
type PreviewOutput struct {
	// Version is the version shown: the one that was judged.
	Version object.Version
	// Kind is what it is shown as.
	Kind preview.Kind
	// Length is how many bytes Body yields when it is read to its end:
	// the size of the version, or for the text kinds at most
	// PreviewTextSize. Truncated says that the version has more.
	Length    int64
	Truncated bool
	// Converted is the kind of the version when Body yields not its bytes
	// but a PNG converted from them - a TIFF (ADR-0055) - and Length is
	// the PNG's; empty when Body yields the version's own bytes.
	Converted preview.Kind
	// Body yields the bytes. Every byte it returns has been authenticated,
	// as a download's are; it fails rather than end short. The caller must
	// close it.
	Body io.ReadCloser
}

// Preview opens an object version for the console to show (ADR-0028).
//
// The caller must be allowed s3:GetObject - s3:GetObjectVersion for a named
// version - and, on the version thus resolved, admin:PreviewObject; for the
// user who committed that version, the second is allowed unless a policy
// denies it (iam.Decide, with Request.ObjectCreator). Only then is anything
// said of the version: an object under SSE-C wraps
// domain.ErrCustomerKeyRequired; one of a type no preview has, or whose bytes
// are not of the kind its type says, domain.ErrNotPreviewable; one larger
// than the node's cap - but for the text kinds, of which the first
// PreviewTextSize bytes are shown - or an image of too many pixels,
// domain.ErrPreviewTooLarge. Size and type are judged before any shard is
// read; the kind from the first bytes, and an image's size from at most
// preview.BoundsHeadSize of them. The frames of a GIF are checked to its
// end as the body is read: the body fails at one that reaches past the
// screen.
//
// A TIFF is converted into a PNG (ADR-0055). The node's one place for a
// conversion (ports.ImageConverter) is reserved first - before any shard is
// read where its type names it, after its first bytes where they do - and a
// second at a time is refused with domain.ErrTooManyRequests; the place is
// held until the PNG's body is closed. It is then
// read whole - at most the smaller of the cap and preview.MaxConvertedSize,
// judged by its size before any shard is read where its type names it -
// judged by its first directory and the memory its conversion takes
// (preview.TIFFBounds), and converted. Without a converter a TIFF wraps
// domain.ErrNotPreviewable.
//
// At most PreviewsPerPrincipal previews of one caller, and PreviewsPerNode
// of all, are read at once: beyond, domain.ErrTooManyRequests. A preview
// counts as a download, once, when its body is closed (ADR-0016).
func (s *ObjectService) Preview(ctx context.Context, principal iam.Principal, in PreviewInput) (PreviewOutput, error) {
	release := s.governor.Foreground(principal, LoadDownload)
	out, err := s.preview(ctx, principal, in)
	if err != nil || out.Body == nil {
		release()
	} else {
		out.Body = &releasedBody{ReadCloser: out.Body, release: release}
	}
	if err != nil {
		return PreviewOutput{}, fmt.Errorf("object.Preview: %w", err)
	}
	return out, nil
}

// PreviewMaxSize is the largest object, but for the text kinds, this
// service previews.
func (s *ObjectService) PreviewMaxSize() int64 {
	return s.previewMaxSize
}

// convertedMaxSize is the largest image converted for a preview: the
// smaller of the cap and preview.MaxConvertedSize (ADR-0055).
func (s *ObjectService) convertedMaxSize() int64 {
	return min(s.previewMaxSize, preview.MaxConvertedSize)
}

func (s *ObjectService) preview(ctx context.Context, principal iam.Principal, in PreviewInput) (PreviewOutput, error) {
	var ref *object.VersionRef
	if in.VersionID != "" {
		parsed, err := object.ParseVersionRef(in.VersionID)
		if err != nil {
			return PreviewOutput{}, err
		}
		ref = &parsed
	}
	var lastData object.ID
	for attempt := 1; ; attempt++ {
		out, judged, err := s.previewOnce(ctx, principal, in, ref)
		// As for Get: when what was judged was replaced or deleted
		// underneath before it could be opened, the object is judged anew,
		// from the start - who made what is there now included.
		gone := errors.Is(err, domain.ErrShardNotFound) || errors.Is(err, domain.ErrIntegrity)
		if judged != nil && gone && attempt < getAttempts && judged.DataID != lastData {
			lastData = judged.DataID
			continue
		}
		return out, err
	}
}

// previewOnce judges the version a preview is of and opens it. Its place
// among the previews being read is taken once the version was judged, and
// given back by the body's Close - or here, whatever ends the call before
// the body is handed out, a panic included. judged is the version when it
// was judged and could then not be opened, which the caller may try again.
func (s *ObjectService) previewOnce(
	ctx context.Context, principal iam.Principal, in PreviewInput, ref *object.VersionRef,
) (out PreviewOutput, judged *object.Version, err error) {
	version, expected, err := s.previewTarget(ctx, principal, in.Bucket, in.Key, ref)
	if err != nil {
		return PreviewOutput{}, nil, err
	}
	release, err := s.previews.admit(actorOf(principal))
	if err != nil {
		return PreviewOutput{}, nil, err
	}
	handed := false
	// The node's one place for a conversion: taken before a byte of a TIFF
	// is read - of a typed one before it is opened - and given back on
	// every way out but one: a PNG handed out keeps it until its body is
	// closed, so that a node holds one converted PNG at a time however
	// slowly it is read.
	var place ports.ImageConversion
	defer func() {
		if !handed {
			release()
			if place != nil {
				place.Release()
			}
		}
	}()
	if expected.Converted() {
		if place, err = s.converter.Reserve(ctx); err != nil {
			return PreviewOutput{}, nil, fmt.Errorf("ObjectService.previewOnce: %w", err)
		}
	}
	length, truncated := version.Size, false
	get := GetInput{Bucket: in.Bucket, Key: in.Key}
	if expected.Textual() && version.Size > PreviewTextSize {
		length, truncated = PreviewTextSize, true
		get.Range = &object.RangeSpec{First: 0, Last: PreviewTextSize - 1}
	}
	// Exactly the version that was judged: never "the current one" again,
	// which may be another by now.
	opened, err := s.open(ctx, version, get)
	if err != nil {
		return PreviewOutput{}, &version, err
	}
	kind, body, err := previewBodyOf(version.ContentType, opened.Body)
	if err != nil {
		_ = opened.Body.Close()
		return PreviewOutput{}, nil, err
	}
	var (
		converted preview.Kind
		closer    io.Closer = opened.Body
	)
	if kind.Converted() && place == nil {
		// Untyped: the bytes said TIFF, and only its first bytes are read.
		if err = s.convertible(version.Size); err == nil {
			place, err = s.converter.Reserve(ctx)
		}
		if err != nil {
			_ = opened.Body.Close()
			return PreviewOutput{}, nil, fmt.Errorf("ObjectService.previewOnce: %w", err)
		}
	}
	if kind.Converted() {
		png, err := s.convert(ctx, place, kind, body, version.Size)
		// Read to its end, or refused: the version's body is done with.
		_ = opened.Body.Close()
		if err != nil {
			return PreviewOutput{}, nil, err
		}
		body, length, converted, closer = png.Body, png.Length, kind, io.NopCloser(nil)
	}
	closed := func() {
		release()
		if place != nil {
			place.Release()
		}
		if s.access != nil {
			s.access.Download(principal, version)
		}
	}
	handed = true
	return PreviewOutput{
		Version: version, Kind: kind, Length: length, Truncated: truncated, Converted: converted,
		Body: &countedBody{ReadCloser: readCloser{Reader: body, Closer: closer}, count: closed},
	}, nil, nil
}

// previewTarget resolves the version a preview is of and judges it, before
// any of its bytes are read: whether the caller may see it - as a download,
// then as a preview by assignment or ownership of that very version -
// whether its key is the deployment's, and whether its type and size let it
// be shown. It returns the kind its stored type names, or "" when the bytes
// are to say.
func (s *ObjectService) previewTarget(
	ctx context.Context, principal iam.Principal, bucketName, key string, ref *object.VersionRef,
) (object.Version, preview.Kind, error) {
	version, err := s.head(ctx, principal, bucketName, key, ref)
	if err != nil {
		return object.Version{}, "", err
	}
	// Who made the version comes from the version, never from the caller.
	if err := s.authz.Authorize(ctx, iam.Request{
		Principal: principal, Action: iam.ActionPreviewObject, Resource: iam.Resource{Bucket: bucketName, Key: key},
		ObjectCreator: version.CreatedBy,
	}); err != nil {
		return object.Version{}, "", err
	}
	if version.Encryption.Mode == object.SSEC {
		return object.Version{}, "", fmt.Errorf("%w: the object is encrypted with a customer key, which a preview never holds", domain.ErrCustomerKeyRequired)
	}
	expected, err := preview.Expected(version.ContentType)
	if err != nil {
		return object.Version{}, "", err
	}
	if !expected.Textual() && version.Size > s.previewMaxSize {
		return object.Version{}, "", fmt.Errorf("%w: the object is %d bytes; a preview is at most %d", domain.ErrPreviewTooLarge, version.Size, s.previewMaxSize)
	}
	if expected.Converted() {
		if err := s.convertible(version.Size); err != nil {
			return object.Version{}, "", err
		}
	}
	return version, expected, nil
}

// convertible says whether an image of size bytes may be converted for a
// preview: there is a converter, and the image is not too large for it.
func (s *ObjectService) convertible(size int64) error {
	if s.converter == nil {
		return fmt.Errorf("%w: this node converts no image for a preview", domain.ErrNotPreviewable)
	}
	if most := s.convertedMaxSize(); size > most {
		return fmt.Errorf("%w: the image is %d bytes; one converted for a preview is at most %d", domain.ErrPreviewTooLarge, size, most)
	}
	return nil
}

// convert reads an image of the kind given, of size bytes as its version
// says, whole, judges it, and has the place reserved for its conversion
// make a PNG of it (ADR-0055).
func (s *ObjectService) convert(
	ctx context.Context, place ports.ImageConversion, kind preview.Kind, body io.Reader, size int64,
) (ports.Converted, error) {
	most := s.convertedMaxSize()
	// Read into one buffer of the size the version says, so that the
	// image is not copied as it grows.
	var read bytes.Buffer
	read.Grow(int(max(min(size, most), 0) + 1))
	if _, err := read.ReadFrom(io.LimitReader(body, most+1)); err != nil {
		return ports.Converted{}, fmt.Errorf("ObjectService.convert: %w", err)
	}
	data := read.Bytes()
	if int64(len(data)) > most {
		return ports.Converted{}, fmt.Errorf("ObjectService.convert: %w: the image is more than %d bytes", domain.ErrPreviewTooLarge, most)
	}
	if _, err := preview.TIFFBounds(data); err != nil {
		return ports.Converted{}, fmt.Errorf("ObjectService.convert: %w", err)
	}
	png, err := place.ToPNG(ctx, kind, data, ports.ConvertLimits{
		MaxBytes: most, MaxSide: preview.MaxImageSide, MaxPixels: preview.MaxConvertedPixels,
	})
	if err != nil {
		return ports.Converted{}, fmt.Errorf("ObjectService.convert: %w", err)
	}
	return png, nil
}

// previewBodyOf reads the first bytes of an object, decides from them and
// its stored type what it is shown as and, for an image, whether it is not
// too large to be; and returns the whole of what body yields, those first
// bytes included. A GIF's frames are checked to its end as it is read. An
// image to be converted is judged once it is read whole, since a TIFF often
// keeps its directory after its pixels.
func previewBodyOf(storedType string, body io.Reader) (preview.Kind, io.Reader, error) {
	head, err := readHead(body, preview.HeadSize)
	if err != nil {
		return "", nil, err
	}
	kind, err := preview.Classify(storedType, head)
	if err != nil {
		return "", nil, err
	}
	if kind.Image() && !kind.Converted() {
		if len(head) == preview.HeadSize {
			more, err := readHead(body, preview.BoundsHeadSize-preview.HeadSize)
			if err != nil {
				return "", nil, err
			}
			head = append(head, more...)
		}
		if _, err := preview.ImageBounds(kind, head); err != nil {
			return "", nil, err
		}
	}
	whole := io.MultiReader(bytes.NewReader(head), body)
	if kind == preview.KindGIF {
		whole = &checkedReader{reader: whole, check: preview.NewGIFFrames()}
	}
	return kind, whole, nil
}

// readHead reads up to n bytes; fewer only when the body ends.
func readHead(body io.Reader, n int) ([]byte, error) {
	head := make([]byte, n)
	got, err := io.ReadFull(body, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return head[:got], nil
}

// checkedReader hands every byte it reads to a check, and fails - for good,
// and without the bytes of the read that the check refused - once the check
// fails.
type checkedReader struct {
	reader io.Reader
	check  io.Writer
	err    error
}

// Read implements io.Reader.
func (r *checkedReader) Read(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.reader.Read(p)
	if n > 0 {
		if _, failed := r.check.Write(p[:n]); failed != nil {
			r.err = fmt.Errorf("object.Preview: %w", failed)
			return 0, r.err
		}
	}
	return n, err
}

// readCloser is a reader closed by another.
type readCloser struct {
	io.Reader
	io.Closer
}
