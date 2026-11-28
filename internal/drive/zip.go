package drive

import "time"

// ZipEntry is one member of a personal export. Directories end in "/" and have no Blob.
type ZipEntry struct {
	Path     string
	Blob     string
	Sealed   bool
	Size     int64
	Modified time.Time
	Keys     Keys // what Blob is sealed under
}
