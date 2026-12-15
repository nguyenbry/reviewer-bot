package lintrules

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// exhaustruct is load-bearing: a struct literal that fails it has a forgotten
// field. Set the field. Never silence the linter. ruleguard cannot see
// comments, so this test reads every Go file of the module and fails any
// //nolint directive that names exhaustruct.
var nolintDirective = regexp.MustCompile(`//\s*nolint:([\w,-]+)`)

func TestNoDirectiveSilencesExhaustruct(t *testing.T) {
	t.Parallel()

	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && path != ".." && (entry.Name() == "testdata" || strings.HasPrefix(entry.Name(), ".")) {
			return filepath.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, match := range nolintDirective.FindAllStringSubmatch(string(src), -1) {
			for linter := range strings.SplitSeq(match[1], ",") {
				if strings.HasPrefix(linter, "exhaustruct") {
					rel := filepath.ToSlash(strings.TrimPrefix(path, "../"))
					t.Errorf("%s silences exhaustruct with //nolint. A literal that fails it has a forgotten field: set the field, never silence the linter", rel)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk module: %v", err)
	}
}
