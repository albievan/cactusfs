package bucket_test

import (
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/domain/bucket"
)

// builderFrom makes a name builder of fuzzed bytes: three bytes a part (its
// length or the rest, its role, its class) and one for the extension rule
// and the source of the item. Most of what it makes is not valid, which
// tests Validate; what is valid tests Match.
func builderFrom(spec []byte) bucket.NameBuilder {
	roles := []bucket.PartRole{bucket.RoleItem, bucket.RoleSub, bucket.RoleSequence, bucket.RoleIgnore, bucket.RoleLiteral}
	classes := []bucket.CharClass{bucket.CharDigits, bucket.CharAlnum, bucket.CharAny, ""}
	exts := []bucket.ExtensionRule{bucket.ExtensionRequired, bucket.ExtensionOptional, bucket.ExtensionNone}
	var b bucket.NameBuilder
	if len(spec) > 0 {
		b.Extension = exts[int(spec[0])%len(exts)]
		if spec[0]&0x80 != 0 {
			b.ItemFrom = bucket.ItemFromFolder
		}
		spec = spec[1:]
	}
	for len(spec) >= 3 && len(b.Parts) < bucket.MaxNameParts+1 {
		p := bucket.NamePart{Role: roles[int(spec[1])%len(roles)], Class: classes[int(spec[2])%len(classes)]}
		switch {
		case p.Role == bucket.RoleLiteral:
			p.Class = ""
			p.Text = strings.Repeat("_x9-"[spec[2]%4:spec[2]%4+1], int(spec[0])%4+1)
		case spec[0] == 0:
			p.Rest = true
		default:
			p.Length = int(spec[0]) % 70
		}
		b.Parts = append(b.Parts, p)
		spec = spec[3:]
	}
	return b
}

// FuzzNameBuilder holds Match to its promises: it never panics, and what it
// matches is the name cut into its parts - joined again with the extension
// they are the name - with an item and sub-buckets that name sub-buckets, a
// sequence of digits, and as many sub-buckets as the builder has.
func FuzzNameBuilder(f *testing.F) {
	f.Add([]byte{1, 0, 0, 1, 3, 1, 1}, "023123ABC.jpg")
	f.Add([]byte{1, 6, 0, 0, 0, 3, 2}, "023123 holiday.jpg")
	f.Add([]byte{0, 6, 0, 0, 1, 4, 0, 0, 2, 0}, "023123_12.jpg")
	f.Add([]byte{0x81, 0, 3, 2}, "IMG 0001.JPG")
	f.Add([]byte{2, 2, 1, 1, 6, 0, 0}, "ab023123")
	f.Add([]byte{1}, "")
	f.Fuzz(func(t *testing.T, spec []byte, name string) {
		b := builderFrom(spec)
		m, ok := b.Match(name)
		if !ok {
			return
		}
		if b.Validate() != nil {
			t.Fatalf("a builder that is not valid matched %q", name)
		}
		again := strings.Join(m.Parts, "")
		if m.Ext != "" {
			again += "." + m.Ext
		}
		if again != name || len(m.Parts) != len(b.Parts) {
			t.Fatalf("the parts %q and the extension %q are not %q", m.Parts, m.Ext, name)
		}
		if b.ItemFrom == bucket.ItemFromFolder {
			if m.Item != "" {
				t.Fatalf("an item %q from a name whose item is the folder", m.Item)
			}
		} else if bucket.ValidateSubBucketName(m.Item) != nil {
			t.Fatalf("the item %q names no sub-bucket", m.Item)
		}
		if len(m.Subs) != b.Subs() {
			t.Fatalf("%d sub-buckets, and the builder has %d", len(m.Subs), b.Subs())
		}
		for _, sub := range m.Subs {
			if bucket.ValidateSubBucketName(sub) != nil {
				t.Fatalf("the sub-bucket %q names none", sub)
			}
		}
		if strings.Trim(m.Seq, "0123456789") != "" || (m.Seq == "") == b.HasSequence() {
			t.Fatalf("the sequence %q of a builder with one: %v", m.Seq, b.HasSequence())
		}
	})
}
