package pii

import "testing"

func TestLocatorRoundTripsDetectedFindings(t *testing.T) {
	text := "primeira linha\ncontato a@b.com, CPF 529.982.247-25\n"
	findings := Detect(text)
	if len(findings) == 0 {
		t.Fatal("precondition: the sample must yield findings")
	}
	loc := NewLocator(text)
	for _, f := range findings {
		start := loc.Offset(f)
		if got := loc.Finding(f.Category, start, start+f.Length); got != f {
			t.Fatalf("round trip %+v -> %+v", f, got)
		}
	}
	if loc.Offset(Finding{Line: 99}) != -1 {
		t.Fatal("a line past the end has no offset")
	}
}
