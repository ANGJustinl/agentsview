package rawcapture

import "os"

// DirectoryIdentity identifies the current directory at path. An unreadable,
// replaced, or symlinked directory gives callers no availability evidence.
func DirectoryIdentity(path string) string {
	before, err := os.Lstat(path)
	if err != nil || !before.IsDir() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) {
		return ""
	}
	return stableFileIdentity(f, info)
}
