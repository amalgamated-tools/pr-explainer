package diff

import (
	"strings"
	"testing"
)

const sample = `diff --git a/app/server.go b/app/server.go
index 1111111..2222222 100644
--- a/app/server.go
+++ b/app/server.go
@@ -10,4 +10,5 @@ func main() {
 	a := 1
-	b := 2
+	b := 3
+	c := 4
 	return
diff --git a/package-lock.json b/package-lock.json
index 3333333..4444444 100644
--- a/package-lock.json
+++ b/package-lock.json
@@ -1,1 +1,1 @@
-{"v":1}
+{"v":2}
diff --git a/docs/new.md b/docs/new.md
new file mode 100644
index 0000000..5555555
--- /dev/null
+++ b/docs/new.md
@@ -0,0 +1,2 @@
+# Title
+body
diff --git a/old.txt b/renamed.txt
similarity index 100%
rename from old.txt
rename to renamed.txt
diff --git a/img.png b/img.png
new file mode 100644
index 0000000..6666666
Binary files /dev/null and b/img.png differ
`

func TestParse(t *testing.T) {
	files, err := Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 5 {
		t.Fatalf("got %d files, want 5", len(files))
	}
	srv := files[0]
	if srv.Path != "app/server.go" || srv.Status != "modified" || srv.Noise {
		t.Errorf("server.go parsed wrong: %+v", srv)
	}
	got := []Line{}
	for _, l := range srv.Hunks[0].Lines {
		got = append(got, Line{Kind: l.Kind, Old: l.Old, New: l.New})
	}
	want := []Line{
		{Kind: Context, Old: 10, New: 10},
		{Kind: Removed, Old: 11},
		{Kind: Added, New: 11},
		{Kind: Added, New: 12},
		{Kind: Context, Old: 12, New: 13},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d: got %+v want %+v", i, got[i], want[i])
		}
	}
	if !files[1].Noise {
		t.Error("package-lock.json should be noise")
	}
	if files[2].Status != "added" || files[2].Path != "docs/new.md" {
		t.Errorf("new file parsed wrong: %+v", files[2])
	}
	if files[3].Status != "renamed" || files[3].OldPath != "old.txt" || files[3].Path != "renamed.txt" {
		t.Errorf("rename parsed wrong: %+v", files[3])
	}
	if !files[4].Binary || files[4].Path != "img.png" || files[4].Status != "added" {
		t.Errorf("binary parsed wrong: %+v", files[4])
	}
}

func TestAnnotate(t *testing.T) {
	files, _ := Parse(sample)
	out := Annotate(files, 10000)
	for _, want := range []string{"H10   \ta := 1", "B11 - \tb := 2", "H11 + \tb := 3", "H13   \treturn", "### docs/new.md (added, +2 -0)"} {
		if !strings.Contains(out, want) {
			t.Errorf("annotation missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "package-lock") {
		t.Error("noise file should not be annotated")
	}
}

func TestHashIgnoresContextAndSHAs(t *testing.T) {
	a, _ := Parse(sample)
	shifted := strings.Replace(sample, "@@ -10,4 +10,5 @@", "@@ -20,4 +20,5 @@", 1)
	shifted = strings.Replace(shifted, "index 1111111..2222222", "index aaaaaaa..bbbbbbb", 1)
	b, _ := Parse(shifted)
	if Hash(a) != Hash(b) {
		t.Error("hash should ignore hunk offsets and index lines")
	}
	changed, _ := Parse(strings.Replace(sample, "+\tc := 4", "+\tc := 5", 1))
	if Hash(a) == Hash(changed) {
		t.Error("hash should change when content changes")
	}
	if Hash(a, "v1") == Hash(a, "v2") {
		t.Error("hash should include version")
	}
}
