package avatar

import (
	"io/fs"
	"os"
)

// Open opens an avatar that somebody uploaded. Every other name, such as that
// of a note about a pending deletion, is answered as a file that does not
// exist.
func Open(directory, filename string) (*os.File, error) {
	if directory == "" || !isOwnedFilename(filename) {
		return nil, fs.ErrNotExist
	}
	return os.OpenInRoot(directory, filename)
}
