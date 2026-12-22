package vfs

import "testing"

func TestGetMaxArchiveEntrySize(t *testing.T) {
	const def = int64(10 * 1024 * 1024)
	for in, want := range map[string]int64{
		"":              def,
		"5MB":           5 * 1024 * 1024,
		"2GB":           2 * 1024 * 1024 * 1024,
		"4096":          4096,
		"abcMB":         def, // must not become 10 MiB * 1 MiB, i.e. no limit
		"xGB":           def,
		"junk":          def,
		"-1MB":          def,
		"0":             def,
		"99999999999GB": def, // overflows int64
	} {
		t.Setenv("EMDEX_MAX_ARCHIVE_ENTRY_SIZE", in)
		if got := getMaxArchiveEntrySize(); got != want {
			t.Errorf("%q: got %d, want %d", in, got, want)
		}
	}
}
