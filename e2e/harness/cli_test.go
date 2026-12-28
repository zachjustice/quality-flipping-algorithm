package harness

import "testing"

func TestCollectUsesOnlyAnExplicitWiki(t *testing.T) {
	w := NewWorkdir(t)
	inherited := NewFakeWiki(t, "../testdata/wiki")
	t.Setenv("FLIP_API_BASE", inherited.BaseURL())
	// A blank base would select the public Wiki. Trap that request locally.
	t.Setenv("HTTPS_PROXY", inherited.BaseURL())
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")

	const now = 1787273002 // testdata/wiki capture
	args := []string{"collect", "--backfill-hours=0"}
	if result := w.Run(t, "", now, args...); result.ExitCode != 1 {
		t.Fatalf("collect without an explicit Wiki = %+v, want an unavailable market", result)
	}
	explicit := NewFakeWiki(t, "../testdata/wiki")
	w.MustRun(t, explicit.BaseURL(), now, args...)
	if inherited.Requests() != 0 || explicit.Requests() == 0 {
		t.Fatalf("Wiki requests: inherited %d, explicit %d", inherited.Requests(), explicit.Requests())
	}
}
