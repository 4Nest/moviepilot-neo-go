package pluginsdk

import "testing"

func TestManifestNormalizeBinaryDotSlashAndValidateSafety(t *testing.T) {
	m := Manifest{
		APIVersion: CurrentAPIVersion,
		Runtime:    RuntimeBinary,
		ID:         "NormBinPlug",
		Version:    "1.0.0",
		Binary:     " ./bin//./demo-bin ",
	}
	m.Normalize()
	if m.Binary != "bin/demo-bin" {
		t.Fatalf("expected normalized binary bin/demo-bin, got %q", m.Binary)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("normalized manifest should be valid: %v", err)
	}

	for _, badBin := range []string{"/etc/passwd", "../evil", "bin/../../evil", "./", ".", `bin\demo`} {
		bad := Manifest{
			APIVersion: CurrentAPIVersion,
			Runtime:    RuntimeBinary,
			ID:         "BadBinPlug",
			Version:    "1.0.0",
			Binary:     badBin,
		}
		bad.Normalize()
		if err := bad.Validate(); err == nil {
			t.Fatalf("expected Validate to reject unsafe binary %q (normalized=%q)", badBin, bad.Binary)
		}
	}
}
