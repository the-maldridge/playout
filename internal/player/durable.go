package player

import "os"

// syncDir flushes a directory's entries to disk, so a rename into it
// survives a power cut: fsyncing a file makes its bytes durable, but its
// name is an entry in the directory. Best effort: some platforms (Windows)
// cannot sync a directory, and the rename itself has already succeeded.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
