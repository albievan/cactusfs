package porttest

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/albievan/cactusfs/internal/domain"
	"github.com/albievan/cactusfs/internal/domain/bucket"
	"github.com/albievan/cactusfs/internal/domain/delivery"
	"github.com/albievan/cactusfs/internal/ports"
)

// What entry schema 11 added to the metadata ports (ADR-0043, ADR-0044), in
// memory and with the rules of the real store: sub-buckets without a limit,
// read one at a time or a page at a time; the transformations of a bucket;
// and a put that is made only if its key holds no live object (PutVersion).

// canonicalTransformations reports whether a transformations document can
// be a bucket's: one bucket.ParseTransformations reads and writes back byte
// for byte, of a bucket whose name an outbox row can carry.
func canonicalTransformations(bucketName string, document []byte) error {
	if _, err := delivery.ParseConsumer(string(delivery.ConsumerTransform) + ":" + bucketName); err != nil {
		return fmt.Errorf("%w: bucket %s cannot have transformations", domain.ErrInvalidArgument, bucketName)
	}
	parsed, err := bucket.ParseTransformations(document)
	if err != nil {
		return err
	}
	canonical, err := parsed.Document()
	if err != nil {
		return err
	}
	if !bytes.Equal(canonical, document) {
		return fmt.Errorf("%w: a transformations document that is not in its canonical form", domain.ErrInvalidArgument)
	}
	return nil
}

// transformCursorOf returns the name of the cursor of a bucket's
// transformations: "t:<bucket>".
func transformCursorOf(bucketName string) string {
	return delivery.Consumer{Kind: delivery.ConsumerTransform, Target: bucketName}.String()
}

// transformedBy reports whether a row is for the cursor named: the
// transformations of its bucket, when the name is "t:<bucket>".
func transformedBy(item delivery.Item, cursor string) bool {
	bucketName, found := strings.CutPrefix(cursor, string(delivery.ConsumerTransform)+":")
	return found && item.Bucket == bucketName && item.Transformed()
}

// keepTransformCursor makes the cursor of a bucket's transformations when it
// is given its first document, beginning at this change, and removes it -
// and trims the outbox - when the document is removed. The caller holds mu.
func (m *MemMetadata) keepTransformCursor(bucketName string, document []byte) {
	name := transformCursorOf(bucketName)
	_, defined := m.cursors[name]
	switch {
	case len(document) > 0 && !defined:
		m.seq++
		here := delivery.Seq{Index: m.seq}
		m.cursors[name] = delivery.Cursor{Target: name, From: here, Acked: here}
	case len(document) == 0 && defined:
		delete(m.cursors, name)
		m.trim()
	}
}

// ListSubBucketsPage implements ports.SubBucketStore.
func (m *MemMetadata) ListSubBucketsPage(
	_ context.Context, bucketName, startAfter, namePrefix string, limit int,
) ([]bucket.SubBucket, string, error) {
	if limit < 1 || limit > ports.MaxSubBucketPage {
		return nil, "", fmt.Errorf("%w: a page of %d sub-buckets, from 1 to %d", domain.ErrInvalidArgument, limit, ports.MaxSubBucketPage)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.buckets[bucketName]; !ok {
		return nil, "", fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
	}
	var page []bucket.SubBucket
	for _, name := range slices.Sorted(maps.Keys(m.subs[bucketName])) {
		if name <= startAfter || !strings.HasPrefix(name, namePrefix) {
			continue
		}
		if len(page) == limit {
			return page, page[len(page)-1].Name, nil
		}
		page = append(page, cloneSubBucket(m.subs[bucketName][name]))
	}
	return page, "", nil
}

// GetSubBucketAccess implements ports.BucketAccessReader: the policy of a
// bucket and one of its sub-buckets, under one hold of the lock.
func (m *MemMetadata) GetSubBucketAccess(_ context.Context, bucketName, sub string) (ports.BucketAccess, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.buckets[bucketName]; !ok {
		return ports.BucketAccess{}, fmt.Errorf("%w: %s", domain.ErrBucketNotFound, bucketName)
	}
	var access ports.BucketAccess
	if document := m.config[bucketName][bucket.ConfigPolicy]; len(document) > 0 {
		access.Policy = append([]byte(nil), document...)
	}
	if found, ok := m.subs[bucketName][sub]; ok && sub != "" {
		access.SubBuckets = []bucket.SubBucket{cloneSubBucket(found)}
	}
	return access, nil
}
