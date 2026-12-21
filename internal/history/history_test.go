package history

import "testing"

// These values come from the original Python implementation. Keeping them
// stable preserves existing history and favorite rows across the migration.
func TestIdentityMatchesPython(t *testing.T) {
	cases := []struct {
		record map[string]any
		want   string
	}{
		{
			map[string]any{"source": "demo_py", "video_id": "hevc", "flag": "本地线路", "episode_key": "", "episode_id": "ep1"},
			"ff0edd1f3a3603e51b0e9b3af2245541d92b3778b6840cf589a5a58c42bcc98b",
		},
		{
			map[string]any{"source": "好看视频", "video_id": `v"1`, "flag": `线路\1`, "episode_key": "第1集"},
			"257974587ca7475086d4ae63dcb2f5db148af8806de8240711e0df7fd3db4ab3",
		},
	}
	for _, item := range cases {
		if got := identity(item.record); got != item.want {
			t.Errorf("identity(%v) = %s, want %s", item.record, got, item.want)
		}
	}
}

func TestFavoriteAndSettingsKeysMatchPython(t *testing.T) {
	favorite, err := FavoriteKey("demo_py", "hevc")
	if err != nil {
		t.Fatal(err)
	}
	if favorite != "9543b65eec133dc5d03d93935288a065da5cb120bb39f7a0bcf1133221c792bc" {
		t.Errorf("favorite key = %s", favorite)
	}
	settings, err := SettingsKey("好看", "影片1")
	if err != nil {
		t.Fatal(err)
	}
	if settings != "7c4bfaa4af669c998ef9bbcf41a965ecd12a6c6e822b4d9ebab8f3e134fb6c42" {
		t.Errorf("settings key = %s", settings)
	}
	global, err := SettingsKey("", "")
	if err != nil || global != "global" {
		t.Errorf("global settings key = %s, %v", global, err)
	}
}
