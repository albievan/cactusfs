package repo

import "io"

// SignForTest appends to a manifest body the HMAC a manifest of the keys
// ends in, so that FuzzManifest reaches the decoder behind the HMAC. It
// exists in tests only.
func (k Keys) SignForTest(body []byte) []byte {
	sum := mac(k.mac[:], []byte("manifest"), body)
	return append(append([]byte(nil), body...), sum[:]...)
}

// AllForTest returns the eight derived keys, so that a test can check they
// are distinct. It exists in tests only.
func (k Keys) AllForTest() [][keySize]byte {
	return [][keySize]byte{k.chunk, k.page, k.list, k.config, k.manifest, k.mac, k.dedup, k.index}
}

// SealChunk, SealPage, SealChunkList and SealConfig seal with the entropy a
// test gives, so that the golden vectors and the tests pin the format's
// bytes. The product seals content-addressed objects with SealContent only
// (ADR-0058 item 4). They exist in tests only.
func (k Keys) SealChunk(plaintext []byte, entropy io.Reader) ([]byte, Ref, error) {
	return k.sealChunk(plaintext, entropy)
}

// SealPage: see SealChunk.
func (k Keys) SealPage(p Page, entropy io.Reader) ([]byte, PageRef, error) {
	return k.sealPage(p, entropy)
}

// SealChunkList: see SealChunk.
func (k Keys) SealChunkList(refs []Ref, entropy io.Reader) ([]byte, Ref, error) {
	return k.sealChunkList(refs, entropy)
}

// SealConfig: see SealChunk.
func (k Keys) SealConfig(d ConfigDocument, entropy io.Reader) ([]byte, ConfigRef, error) {
	return k.sealConfig(d, entropy)
}

// ContentEntropyForTest is contentEntropy. It exists in tests only.
func (k Keys) ContentEntropyForTest(class Class, id ID) (io.Reader, error) {
	return k.contentEntropy(class, id)
}
