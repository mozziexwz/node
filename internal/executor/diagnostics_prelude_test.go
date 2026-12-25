package executor

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// The remote diagnostic must recognise msboost.sh's actual wording instead of
// falling back to a generic execution failure.
func TestDiagnosticPreludeClassifiesInstallerMessages(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	for line, want := range map[string]string{
		"ERROR: SHA-256 verification against the reviewed value failed for engine.tar.gz.": "integrity_failed",
		"ERROR: Could not download gfw.mrs.":                                               "download_failed",
		"ERROR: Downloaded gfw.mrs is empty.":                                              "integrity_failed",
		"ERROR: Mihomo could not load gfw.mrs as a domain rule set.":                       "integrity_failed",
		"engine.tar.gz: FAILED":                                                            "integrity_failed",
		"ERROR: Refusing to overwrite unknown resources: unit":                             "ownership_failed",
		"ERROR: Refusing a symbolic-link installation marker.":                             "ownership_failed",
		"ERROR: Unsupported CPU architecture: riscv64":                                     "unsupported_system",
		"curl: (6) Could not resolve host: github.com":                                     "download_failed",
		"apt-get install step failed":                                                      "execution_failed",
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "private.log"), []byte(line+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		script := diagnosticPrelude + "work='" + filepath.ToSlash(dir) + "'\nmsboost_diagnostic\n"
		out, err := exec.Command(bash, "-c", script).CombinedOutput()
		if err != nil && runtime.GOOS == "windows" {
			t.Skipf("no usable bash on this Windows host: %v", err)
		}
		if err != nil {
			t.Fatalf("%q: %v %s", line, err, out)
		}
		if got := marker(out, "MSBOOST_ERROR_CODE"); got != want {
			t.Errorf("%q classified as %s, want %s", line, got, want)
		}
	}
}
