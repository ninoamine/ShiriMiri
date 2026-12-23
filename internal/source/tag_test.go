package source

import "testing"

func TestPickTag(t *testing.T) {
	cases := []struct {
		tags []string
		want string
	}{
		{[]string{"0.9.0", "0.10.9", "latest", "0.10.2"}, "0.10.9"},
		{[]string{"1.0.0-rc1", "0.9.0"}, "0.9.0"}, // stable beats a newer pre-release
		{[]string{"1.0.0-rc1", "1.0.0-rc2"}, "1.0.0-rc2"},
		{[]string{"v2.1.0", "v2.0.0"}, "v2.1.0"},
	}
	for _, c := range cases {
		if got, err := pickTag("r", c.tags); err != nil || got != c.want {
			t.Errorf("%v: got %q %v, want %q", c.tags, got, err, c.want)
		}
	}
	if _, err := pickTag("r", []string{"latest"}); err == nil {
		t.Error("no semver tag must be an error")
	}
}
