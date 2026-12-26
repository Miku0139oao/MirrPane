package updatecheck

import "testing"

func TestPickLatestChannels(t *testing.T) {
	releases := []Release{
		{TagName: "native-dlls-abc"},
		{TagName: "v0.10.14-beta.3", Prerelease: true},
		{TagName: "v0.10.13"},
		{TagName: "v0.10.15", Draft: true},
		{TagName: "v0.10.14-beta.1", Prerelease: true},
	}
	if _, ok := PickLatest(releases, "0.10.13", false); ok {
		t.Fatal("stable channel offered a prerelease or an equal stable release")
	}
	rel, ok := PickLatest(releases, "0.10.12", false)
	if !ok || rel.TagName != "v0.10.13" {
		t.Fatalf("stable pick from 0.10.12 = %+v, ok=%v", rel, ok)
	}
	rel, ok = PickLatest(releases, "0.10.13", true)
	if !ok || rel.TagName != "v0.10.14-beta.3" {
		t.Fatalf("beta pick = %+v, ok=%v", rel, ok)
	}
	rel, ok = PickLatest(releases, "0.10.14-beta.1", true)
	if !ok || rel.TagName != "v0.10.14-beta.3" {
		t.Fatalf("beta pick from beta.1 = %+v, ok=%v", rel, ok)
	}
	if _, ok := PickLatest(releases, "0.10.14", true); ok {
		t.Fatal("official 0.10.14 should not be offered a beta of the same core")
	}
}
