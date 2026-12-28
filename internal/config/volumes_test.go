package config

import (
	"strings"
	"testing"
)

func TestVolumes(t *testing.T) {
	lookup := func(value string, set bool) func(string) (string, bool) {
		return func(k string) (string, bool) {
			if k != "MEDIA_VOLUMES" {
				return "", false
			}
			return value, set
		}
	}
	tab, err := Volumes(lookup("", false))
	if p, _ := tab.Path("fast:/a"); err != nil || p != "/var/lib/katalog-volumes/fast/a" {
		t.Errorf("without MEDIA_VOLUMES: %q %v", p, err)
	}
	tab, err = Volumes(lookup("media=/srv/a,fast=/srv/b", true))
	if p, _ := tab.Path("media:/a"); err != nil || p != "/srv/a/a" {
		t.Errorf("a table: %q %v", p, err)
	}
	// Refused, and said on one line.
	for _, value := range []string{"", "media", "media=/a,media=/b", "media=a", "media=/a,fast=/a/b", " media=/a", "media=/a\n"} {
		_, err := Volumes(lookup(value, true))
		if err == nil || !strings.HasPrefix(err.Error(), "MEDIA_VOLUMES=") || strings.Contains(err.Error(), "\n") {
			t.Errorf("%q: %v", value, err)
		}
	}
}
