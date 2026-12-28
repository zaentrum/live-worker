package names

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
)

// names.go, names.json and names_test.go are copies from zaentrum/schemas,
// files/v1: names.go at commit 61af528, the two others at fdaa92d, which
// 61af528 left as they were. The rule and its examples are held byte for
// byte: to change them, copy from a newer commit and name it here and in the
// note of names.go. names_test.go differs in one line: it reads names.json
// beside it.
func TestTheCopyIsTheCommitsOwn(t *testing.T) {
	for file, want := range map[string]struct {
		note int // the lines above the copied text
		sum  string
	}{
		"names.go":   {2, "27980d38583783fb7770dcb5119ef40889e3ad5f16f630397e1912b2a726be59"},
		"names.json": {0, "153614fd88ea1b40698b93dd918c2b265cbf8fc7390ec5791f2e90e56aa9fdab"},
	} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for range want.note {
			_, b, _ = bytes.Cut(b, []byte("\n"))
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != want.sum {
			t.Errorf("%s is not what the commit named above holds: %s", file, got)
		}
	}
}
