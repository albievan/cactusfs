package repo

import (
	"strings"

	"github.com/albievan/cactusfs/internal/domain/backup"
)

// The layout of a repository at a destination, below the destination's
// prefix (or in its directory):
//
//	cactusfs-backup-v1/
//	  repo.json
//	  chunks/<2 hex>/<64 hex>
//	  pages/<2 hex>/<64 hex>
//	  lists/<2 hex>/<64 hex>
//	  configs/<2 hex>/<64 hex>
//	  probes/<2 hex>/<64 hex>
//	  manifests/<32 hex>
//
// Every name is made of hex digits the repository chose; nothing of an
// object key, a bucket name or a path the API was given becomes one.
const (
	// Root is the directory of a repository of format 1.
	Root = "cactusfs-backup-v1"
	// HeaderName is the name of its header, which also marks a directory
	// as a repository.
	HeaderName = "repo.json"
	// ManifestDir holds the manifests.
	ManifestDir = "manifests"
)

func classDir(c Class) string {
	switch c {
	case ClassChunk:
		return "chunks"
	case ClassPage:
		return "pages"
	case ClassList:
		return "lists"
	case ClassConfig:
		return "configs"
	case ClassProbe:
		return "probes"
	}
	return ""
}

// ObjectName returns the name, below Root, of a content-addressed object.
func ObjectName(c Class, id ID) (string, error) {
	dir := classDir(c)
	if dir == "" {
		return "", invalid("a manifest is named by its run")
	}
	hexID := id.String()
	return dir + "/" + hexID[:2] + "/" + hexID, nil
}

// ManifestName returns the name, below Root, of a run's manifest.
func ManifestName(runID string) (string, error) {
	if !backup.ValidID(runID) {
		return "", invalid("a run's ID is 32 hex digits")
	}
	return ManifestDir + "/" + runID, nil
}

// ParseName reads a name below Root: the class and ID of a content-addressed
// object, or the run of a manifest. Anything else - something the
// repository did not write - is refused, and a sweep leaves it alone.
func ParseName(name string) (Class, ID, string, error) {
	parts := strings.Split(name, "/")
	if len(parts) == 2 && parts[0] == ManifestDir && backup.ValidID(parts[1]) {
		return ClassManifest, ID{}, parts[1], nil
	}
	if len(parts) == 3 {
		for _, c := range []Class{ClassChunk, ClassPage, ClassList, ClassConfig, ClassProbe} {
			if parts[0] != classDir(c) {
				continue
			}
			id, err := ParseID(parts[2])
			if err != nil || parts[1] != parts[2][:2] {
				break
			}
			return c, id, "", nil
		}
	}
	return 0, ID{}, "", invalid("not a name of the repository")
}
