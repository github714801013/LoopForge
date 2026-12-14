package attachmentstore

import (
	"io"
	"os"
	"time"

	"agentflow/internal/objectstore"
	"agentflow/internal/repo"
)

// File is the read handle shared by object-backed and legacy local
// attachments. http.ServeContent needs Seek; spaces.go checks Stat for a
// regular file before serving.
type File interface {
	io.ReadSeekCloser
	Stat() (os.FileInfo, error)
}

type objectFile struct {
	reader objectstore.Reader
	info   os.FileInfo
}

func newFile(reader objectstore.Reader, object repo.AssistantAttachmentObject, stat objectstore.Object) File {
	name := object.Name
	if name == "" {
		name = object.ID
	}
	modTime := stat.ModTime
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	}
	return &objectFile{
		reader: reader,
		info:   objectInfo{name: name, size: stat.Size, modTime: modTime},
	}
}

func (f *objectFile) Read(p []byte) (int, error) { return f.reader.Read(p) }
func (f *objectFile) Seek(offset int64, whence int) (int64, error) {
	return f.reader.Seek(offset, whence)
}
func (f *objectFile) Close() error               { return f.reader.Close() }
func (f *objectFile) Stat() (os.FileInfo, error) { return f.info, nil }

type objectInfo struct {
	name    string
	size    int64
	modTime time.Time
}

func (i objectInfo) Name() string       { return i.name }
func (i objectInfo) Size() int64        { return i.size }
func (i objectInfo) Mode() os.FileMode  { return 0644 }
func (i objectInfo) ModTime() time.Time { return i.modTime }
func (i objectInfo) IsDir() bool        { return false }
func (i objectInfo) Sys() any           { return nil }
