package logging

import "testing"

func startTestArchive(t testing.TB, dir string) {
	t.Helper()
	if err := StartArchive(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(StopArchive)
}

func archiveMessages(page ArchivePage) []string {
	messages := make([]string, len(page.Entries))
	for i, row := range page.Entries {
		messages[i] = row.Message
	}
	return messages
}
