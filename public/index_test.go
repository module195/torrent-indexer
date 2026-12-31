package public

import (
	"io/fs"
	"slices"
	"testing"
)

// /ui/ serves everything embedded here: only the page, no source file.
func TestUIFilesHoldsOnlyThePage(t *testing.T) {
	var names []string
	err := fs.WalkDir(UIFiles, ".", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, path)
		}
		return err
	})
	if err != nil || !slices.Equal(names, []string{"index.html"}) {
		t.Errorf("files = %v, err = %v", names, err)
	}
}
