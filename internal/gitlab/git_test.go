package gitlab

import "testing"

func TestParseRefsNonBreakingSpace(t *testing.T) {
	const name = "refs/heads/feature\u00a0one"
	for _, sep := range []string{" ", "\t"} {
		if parseRefs([]byte("abc" + sep + name + "\n"))[name] != "abc" {
			t.Fatal("lost branch name")
		}
	}
}
