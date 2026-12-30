package logging

import "testing"

func startTestArchive(t testing.TB, dir string) {
	t.Helper()
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
}
