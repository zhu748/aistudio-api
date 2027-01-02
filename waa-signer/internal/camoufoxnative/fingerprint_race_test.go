package camoufoxnative

import (
	"path/filepath"
	"sync"
	"testing"
)

func TestAccountProfileAndRhythmConcurrentAccess(t *testing.T) {
	storagePath := filepath.Join(t.TempDir(), "acc_test", "storage-state.json")
	opts := Options{
		StorageStatePath: storagePath,
		Locale:           "en-US",
		Timezone:         "America/Los_Angeles",
	}

	const workers = 12
	var wg sync.WaitGroup
	errCh := make(chan error, workers*3)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			localOpts := opts
			if idx%2 == 1 {
				localOpts.Locale = "zh-CN"
			}
			if _, err := AccountFingerprint(localOpts); err != nil {
				errCh <- err
				return
			}
			if _, err := AccountProfileConfig(localOpts); err != nil {
				errCh <- err
				return
			}
			if _, err := AccountRhythm(localOpts); err != nil {
				errCh <- err
				return
			}
		}(i)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent fingerprint/profile/rhythm access failed: %v", err)
	}
}

func TestLocaleFontsCaseInsensitiveRegion(t *testing.T) {
	for _, loc := range []string{"zh-tw", "zh-hk", "zh-mo", "zh-TW"} {
		fonts := localeFonts(loc)
		if len(fonts) == 0 || fonts[0] != "DFKai-SB" {
			t.Fatalf("localeFonts(%q) = %v, expected Traditional Chinese fonts", loc, fonts)
		}
	}
	if fonts := localeFonts("zh-cn"); len(fonts) == 0 || fonts[0] != "DengXian" {
		t.Fatalf("localeFonts(\"zh-cn\") = %v, expected Simplified Chinese fonts", fonts)
	}
}
