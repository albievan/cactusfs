package backups3

// SetBufferBytes sets the largest object r sends whole, so that a test
// sends a small object as signed chunks.
func SetBufferBytes(r *Repository, n int64) {
	r.bufferBytes = n
}
