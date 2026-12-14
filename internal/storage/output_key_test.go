package storage

import "testing"

func TestOutputKeyRejectsTraversalAndForeignObjects(t *testing.T) {
	t.Parallel()
	prefix := "workspaces/a/projects/p/masters/"
	for _, key := range []string{"", "workspaces/b/projects/p/masters/video.mp4", prefix + "../secret", prefix + "nested\\secret", prefix + "/video.mp4", prefix + "./video.mp4"} {
		if ValidateOutputKey(key, prefix) == nil {
			t.Errorf("accepted %q", key)
		}
	}
	if err := ValidateOutputKey(prefix+"rev_1/video.mp4", prefix); err != nil {
		t.Fatal(err)
	}
}
