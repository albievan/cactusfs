package repo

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
