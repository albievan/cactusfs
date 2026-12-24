package filetype_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"testing/quick"

	"github.com/albievan/cactusfs/internal/domain/filetype"
	"github.com/albievan/cactusfs/internal/domain/preview/previewtest"
)

// zipEntry returns the local header of a zip's first entry, stored, with
// its content.
func zipEntry(name, content string) []byte {
	b := make([]byte, 30)
	copy(b, "PK\x03\x04")
	size, nameLen := min(len(content), math.MaxUint16), min(len(name), math.MaxUint16)
	if size < 0 || nameLen < 0 {
		return nil
	}
	binary.LittleEndian.PutUint32(b[18:22], uint32(size))
	binary.LittleEndian.PutUint32(b[22:26], uint32(size))
	binary.LittleEndian.PutUint16(b[26:28], uint16(nameLen))
	b = append(b, name...)
	return append(b, content...)
}

// ftyp returns the first box of an ISO base media file of a brand.
func ftyp(brand string) []byte {
	return append([]byte("\x00\x00\x00\x18ftyp"), brand+"\x00\x00\x00\x00mif1"...)
}

func bmpHead() []byte {
	b := make([]byte, 54)
	copy(b, "BM")
	binary.LittleEndian.PutUint32(b[14:18], 40)
	return b
}

func tarHead() []byte {
	b := make([]byte, 512)
	copy(b, "file.txt")
	copy(b[257:], "ustar\x0000")
	return b
}

const (
	png  = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	ole2 = "\xD0\xCF\x11\xE0\xA1\xB1\x1A\xE1\x00\x00"
	xlsx = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	docx = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	pptx = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
)

func TestOf(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		storedType string
		key        string
		size       int64 // 0 means len(head)
		head       []byte
		want       filetype.Type
	}{
		{"empty", "text/plain", "a.txt", -2, nil, filetype.Empty},
		{"no head", "", "a", 10, nil, filetype.Binary},
		// image
		{"png", "", "a", 0, []byte(png), filetype.Image},
		{"jpeg", "", "a", 0, []byte("\xFF\xD8\xFF\xE0\x00\x10JFIF"), filetype.Image},
		{"gif", "", "a", 0, []byte("GIF89a\x01\x00"), filetype.Image},
		{"webp", "", "a", 0, []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), filetype.Image},
		{"bmp", "", "a", 0, bmpHead(), filetype.Image},
		{"tiff le", "", "a", 0, []byte("II*\x00\x08\x00\x00\x00"), filetype.Image},
		{"tiff be", "", "a", 0, []byte("MM\x00*\x00\x00\x00\x08"), filetype.Image},
		{"ico", "", "a", 0, []byte("\x00\x00\x01\x00\x01\x00\x10\x10"), filetype.Image},
		{"avif", "", "a", 0, ftyp("avif"), filetype.Image},
		{"heic", "", "a", 0, ftyp("heic"), filetype.Image},
		{"jxl", "", "a", 0, []byte("\xFF\x0A\xFA\x7F"), filetype.Image},
		{"jxl box", "", "a", 0, []byte("\x00\x00\x00\x0CJXL \x0D\x0A\x87\x0A"), filetype.Image},
		{"svg typed", "image/svg+xml", "a", 0, []byte(`<?xml version="1.0"?><svg/>`), filetype.Image},
		{"svg named", "", "logo.SVG", 0, []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`), filetype.Image},
		{"svg name of no xml", "", "logo.svg", 0, []byte("just words"), filetype.Text},
		// pdf
		{"pdf", "application/pdf", "a.pdf", 0, []byte("%PDF-1.7\n"), filetype.PDF},
		{"pdf after junk", "", "a", 0, append(bytes.Repeat([]byte{' '}, 900), "%PDF-1.4"...), filetype.PDF},
		{"pdf too far", "", "a", 0, append(bytes.Repeat([]byte{' '}, 1100), "%PDF-1.4"...), filetype.Text},
		{"pdf after binary", "", "a", 0, append([]byte("\x00\xff\xfe junk "), "%PDF-1.4"...), filetype.PDF},
		{"text quoting pdf", "", "notes.txt", 0, []byte("a PDF begins with %PDF-1.7, as this says"), filetype.Text},
		{"csv quoting pdf", "text/csv", "a.csv", 0, []byte("name,magic\nx,%PDF-1.7\n"), filetype.CSV},
		{"pdf named, quoted late", "", "a.pdf", 0, []byte("garbage line\n%PDF-1.4"), filetype.PDF},
		{"pdf typed, quoted late", "application/pdf", "a", 0, []byte("garbage line\n%PDF-1.4"), filetype.PDF},
		{"text starting ID3", "", "a", 0, []byte("ID3 tags are what this note is about"), filetype.Text},
		{"id3 revision ff", "", "a", 0, []byte("ID3\x03\xff\x00\x00\x00\x0f\x76"), filetype.Binary},
		{"id3 size not syncsafe", "", "a", 0, []byte("ID3\x03\x00\x00\x00\x80\x0f\x76"), filetype.Binary},
		{"text starting OggS", "", "a", 0, []byte("OggS is the capture pattern of Ogg"), filetype.Text},
		// office
		{"odt", "", "a", 0, zipEntry("mimetype", "application/vnd.oasis.opendocument.text"), filetype.Doc},
		{"ods", "", "a", 0, zipEntry("mimetype", "application/vnd.oasis.opendocument.spreadsheet"), filetype.Excel},
		{"odp", "", "a", 0, zipEntry("mimetype", "application/vnd.oasis.opendocument.presentation"), filetype.PowerPoint},
		{"odf other", "", "a", 0, zipEntry("mimetype", "application/vnd.oasis.opendocument.graphics"), filetype.Archive},
		{"rtf", "", "a", 0, []byte(`{\rtf1\ansi hello}`), filetype.Doc},
		{"doc ole2 typed", "application/msword", "a", 0, []byte(ole2), filetype.Doc},
		{"xls ole2 named", "", "a.XLS", 0, []byte(ole2), filetype.Excel},
		{"ppt ole2 typed", "application/vnd.ms-powerpoint", "a", 0, []byte(ole2), filetype.PowerPoint},
		{"ole2 bare", "", "a", 0, []byte(ole2), filetype.Binary},
		{"docx typed", docx, "a", 0, zipEntry("[Content_Types].xml", "<x/>"), filetype.Doc},
		{"xlsx typed", xlsx, "a", 0, zipEntry("[Content_Types].xml", "<x/>"), filetype.Excel},
		{"pptx named", "", "deck.pptx", 0, zipEntry("[Content_Types].xml", "<x/>"), filetype.PowerPoint},
		{"docm named", "", "x.docm", 0, zipEntry("[Content_Types].xml", "<x/>"), filetype.Doc},
		{"type wins over name", xlsx, "a.docx", 0, zipEntry("x", ""), filetype.Excel},
		// archive
		{"zip", "application/zip", "a.zip", 0, zipEntry("a.txt", "hi"), filetype.Archive},
		{"empty zip", "", "a", 0, []byte("PK\x05\x06\x00\x00"), filetype.Archive},
		{"gzip", "", "a", 0, []byte("\x1F\x8B\x08\x00"), filetype.Archive},
		{"bzip2", "", "a", 0, []byte("BZh91AY&SY\x00"), filetype.Archive},
		{"bzip2 text", "", "a", 0, []byte("BZh is not a bzip2 file"), filetype.Text},
		{"xz", "", "a", 0, []byte("\xFD7zXZ\x00\x00"), filetype.Archive},
		{"zstd", "", "a", 0, []byte("\x28\xB5\x2F\xFD\x00"), filetype.Archive},
		{"7z", "", "a", 0, []byte("7z\xBC\xAF\x27\x1C\x00"), filetype.Archive},
		{"rar", "", "a", 0, []byte("Rar!\x1A\x07\x01\x00"), filetype.Archive},
		{"tar", "", "a", 0, tarHead(), filetype.Archive},
		// audio
		{"id3", "", "a", 0, []byte("ID3\x04\x00\x00\x00\x00\x0f\x76"), filetype.Audio},
		{"mp3 frame", "", "a", 0, []byte("\xFF\xFB\x90\x64"), filetype.Audio},
		{"adts", "", "a", 0, []byte("\xFF\xF1\x50\x80"), filetype.Audio},
		{"mpeg reserved", "", "a", 0, []byte("\xFF\xE9\x90\x64"), filetype.Binary},
		{"flac", "", "a", 0, []byte("fLaC\x00"), filetype.Audio},
		{"wav", "", "a", 0, []byte("RIFF\x00\x00\x00\x00WAVEfmt "), filetype.Audio},
		{"m4a", "", "a", 0, ftyp("M4A "), filetype.Audio},
		{"ogg", "", "a.ogg", 0, []byte("OggS\x00\x02"), filetype.Audio},
		{"ogg audio typed", "audio/ogg", "a.ogv", 0, []byte("OggS\x00\x02"), filetype.Audio},
		// video
		{"mp4", "", "a", 0, ftyp("isom"), filetype.Video},
		{"mov", "", "a", 0, ftyp("qt  "), filetype.Video},
		{"3gp", "", "a", 0, ftyp("3gp5"), filetype.Video},
		{"avi", "", "a", 0, []byte("RIFF\x00\x00\x00\x00AVI LIST"), filetype.Video},
		{"mkv", "", "a", 0, []byte("\x1A\x45\xDF\xA3\x01"), filetype.Video},
		{"flv", "", "a", 0, []byte("FLV\x01\x05"), filetype.Video},
		{"ogg video typed", "video/ogg", "a", 0, []byte("OggS\x00\x02"), filetype.Video},
		{"ogv named", "", "a.ogv", 0, []byte("OggS\x00\x02"), filetype.Video},
		{"ftyp other", "", "a", 0, ftyp("abcd"), filetype.Binary},
		{"ftyp of 256 bytes", "", "a", 0, append([]byte("\x00\x00\x01\x00ftyp"), "isom\x00\x00\x00\x00"...), filetype.Video},
		// Every image kind a preview has (PLAN BM.5) is an image here, from
		// the same headers its suite judges; an ISO base media file is an
		// image only for the brands of AVIF and HEIC.
		{"preview bmp", "", "a", 0, previewtest.BMPHeader(10, 10, false), filetype.Image},
		{"preview ico", "", "a", 0, previewtest.ICO(previewtest.ICOImage{Width: 16, Height: 16, Data: previewtest.ICOBitmap(16, 16)}), filetype.Image},
		{"preview avif", "", "a", 0, previewtest.AVIFHeader(10, 10), filetype.Image},
		{"preview heic", "", "a", 0, previewtest.HEICHeader(10, 10), filetype.Image},
		{"preview heic of mif1", "", "a", 0, previewtest.ISOImage([]string{"mif1"}, "hvc1", [2]uint32{10, 10}), filetype.Image},
		{"preview tiff", "", "a", 0, previewtest.TIFFHeader(false, 10, 10, 1, 0), filetype.Image},
		{"preview tiff big-endian", "", "a", 0, previewtest.TIFFHeader(true, 10, 10, 5, 0), filetype.Image},
		{"preview mp4 with items", "", "a", 0, previewtest.ISOImage([]string{"isom", "mp41"}, "av01", [2]uint32{10, 10}), filetype.Video},
		// text
		{"json typed", "application/json; charset=utf-8", "a", 0, []byte(`{"a":1}`), filetype.JSON},
		{"json plus", "application/ld+json", "a", 0, []byte(`{"a":1}`), filetype.JSON},
		{"json named", "", "data.json", 0, []byte(`[1,2]`), filetype.JSON},
		{"xml declared", "", "a", 0, []byte("\xEF\xBB\xBF  <?xml version=\"1.0\"?><a/>"), filetype.XML},
		{"xml typed", "application/xml", "a", 0, []byte("<a/>"), filetype.XML},
		{"xml plus typed", "application/atom+xml", "a", 0, []byte("<feed/>"), filetype.XML},
		{"xml named", "", "a.xml", 0, []byte("<a/>"), filetype.XML},
		{"html doctype", "", "a", 0, []byte("\n<!DOCTYPE html><html>"), filetype.HTML},
		{"html tag", "text/plain", "a.txt", 0, []byte("<HTML><body>"), filetype.HTML},
		{"html typed", "text/html", "a", 0, []byte("<p>hi</p>"), filetype.HTML},
		{"html named", "", "index.htm", 0, []byte("<p>hi</p>"), filetype.HTML},
		{"csv typed", "text/csv", "a", 0, []byte("a,b\n1,2\n"), filetype.CSV},
		{"csv named", "", "A.CSV", 0, []byte("a,b\n1,2\n"), filetype.CSV},
		{"text", "text/plain", "notes", 0, []byte("Hello, world.\n"), filetype.Text},
		{"text with bom", "", "a", 0, []byte("\xEF\xBB\xBFhi"), filetype.Text},
		{"text cut", "", "a", 100, []byte("ab\xE6\x97"), filetype.Text},
		{"text cut but whole", "", "a", 0, []byte("ab\xE6\x97"), filetype.Binary},
		{"text unknown size cut", "", "a", -1, []byte("ab\xE6\x97"), filetype.Text},
		{"nul", "text/plain", "a.txt", 0, []byte("a\x00b"), filetype.Binary},
		{"latin-1", "text/plain", "a.txt", 0, []byte("caf\xE9 au lait"), filetype.Binary},
		// what a hint may not do
		{"pdf name of png bytes", "application/pdf", "a.pdf", 0, []byte(png), filetype.Image},
		{"json name of binary", "application/json", "a.json", 0, []byte{0x01, 0x00, 0x02, 0xFE}, filetype.Binary},
		{"docx type of text", docx, "a.docx", 0, []byte("plain words"), filetype.Text},
		{"svg type of png", "image/svg+xml", "a.svg", 0, []byte(png), filetype.Image},
		{"video type of mp3", "video/mp4", "a.mp4", 0, []byte("ID3\x04\x00\x00\x00\x00\x0f\x76"), filetype.Audio},
		{"binary", "application/octet-stream", "a.bin", 0, []byte{0x01, 0x02, 0x03, 0x00}, filetype.Binary},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			size := tt.size
			switch size {
			case 0:
				size = int64(len(tt.head))
			case -2:
				size = 0
			}
			if got := filetype.Of(tt.storedType, tt.key, size, tt.head); got != tt.want {
				t.Fatalf("Of(%q, %q, %d, %q) = %q, want %q", tt.storedType, tt.key, size, tt.head, got, tt.want)
			}
		})
	}
}

func TestTypes(t *testing.T) {
	t.Parallel()
	want := "empty image pdf doc excel powerpoint text csv json xml html archive audio video binary"
	var got []string
	for _, ty := range filetype.Types() {
		got = append(got, string(ty))
		if !ty.Valid() {
			t.Errorf("%q is not Valid", ty)
		}
	}
	if strings.Join(got, " ") != want {
		t.Errorf("Types() = %v, want %s", got, want)
	}
	if filetype.Type("exe").Valid() {
		t.Error(`"exe" is Valid`)
	}
}

// TestOfLooksAtTheHeadOnly is a property: what follows HeadSize bytes
// changes nothing, and the answer is always one of Types.
func TestOfLooksAtTheHeadOnly(t *testing.T) {
	t.Parallel()
	prop := func(head, tail []byte, storedType, key string) bool {
		size := int64(len(head) + len(tail))
		got := filetype.Of(storedType, key, size, append(append([]byte{}, head...), tail...))
		if !got.Valid() {
			return false
		}
		padded := append(bytes.Repeat([]byte{'a'}, filetype.HeadSize), tail...)
		return filetype.Of(storedType, key, size+filetype.HeadSize, padded) == filetype.Of(storedType, key, size+filetype.HeadSize, padded[:filetype.HeadSize])
	}
	if err := quick.Check(prop, nil); err != nil {
		t.Fatal(err)
	}
}

// FuzzFileTypeOf holds Of to its promises: it never panics, always answers
// one of Types, and never looks past HeadSize bytes.
func FuzzFileTypeOf(f *testing.F) {
	f.Add("", "a", int64(-1), []byte(png))
	f.Add("application/json", "a.json", int64(7), []byte(`{"a":1}`))
	f.Add("", "a.docx", int64(64), zipEntry("mimetype", "application/vnd.oasis.opendocument.text"))
	f.Add("video/ogg", "a.ogv", int64(10), []byte("OggS\x00\x02"))
	f.Add("", "a", int64(0), []byte{})
	f.Add("text/plain", "a", int64(5000), bytes.Repeat([]byte("é"), 2100))
	f.Fuzz(func(t *testing.T, storedType, key string, size int64, head []byte) {
		got := filetype.Of(storedType, key, size, head)
		if !got.Valid() {
			t.Fatalf("Of = %q, not one of Types", got)
		}
		if len(head) > filetype.HeadSize {
			if cut := filetype.Of(storedType, key, size, head[:filetype.HeadSize]); cut != got {
				t.Fatalf("Of looked past HeadSize: %q with the rest, %q without", got, cut)
			}
		}
	})
}
