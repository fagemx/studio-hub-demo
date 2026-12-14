package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func timelineTestShot(key, track string, duration int, params string) ProjectShot {
	return ProjectShot{ID: uuid.New(), ProjectID: uuid.Nil, WorkspaceID: uuid.Nil,
		ShotKey: key, Track: track, DurationMs: duration, ParamsJSON: json.RawMessage(params)}
}

func TestShotKeyRejectsFilesystemSyntax(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"", "x/../../escape", `x\..\escape`, "..", "has space", " leading", "trailing ", "line\nfeed", "角色", strings.Repeat("x", 65)} {
		if err := validateShotKey(key); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("unsafe key %q accepted: %v", key, err)
		}
	}
	for _, key := range []string{"S01_hook", "take-02", strings.Repeat("x", 64)} {
		if err := validateShotKey(key); err != nil {
			t.Errorf("safe key %q rejected: %v", key, err)
		}
	}
}

func TestTimelineNormalizesFourTracksAndPreservesTargetDuration(t *testing.T) {
	t.Parallel()
	shots := []ProjectShot{
		timelineTestShot("V1", TrackVideo, 2000, `{}`),
		timelineTestShot("voice", TrackVoice, 3000, `{"start_ms":500,"volume":0.75,"custom":"keep"}`),
		timelineTestShot("overlay", TrackOverlay, 1000, `{"position":"top-right","opacity":0.5}`),
		timelineTestShot("V2", TrackVideo, 1000, `{}`),
		timelineTestShot("sfx", TrackSFX, 1000, `{"start_ms":2500,"volume":0.25}`),
	}
	takes := map[uuid.UUID]ShotTake{}
	for _, item := range []struct{ index, sourceDuration int }{{0, 4000}, {1, 3000}, {3, 500}} {
		id := uuid.New()
		shots[item.index].ActiveTakeID = &id
		takes[id] = ShotTake{ID: id, ShotID: shots[item.index].ID, Status: TakeStatusReady,
			StorageKey: "media/" + id.String(), DurationMs: item.sourceDuration}
	}
	clips, duration, err := normalizeTimeline(shots, takes)
	if err != nil || duration != 3000 || len(clips) != 5 {
		t.Fatalf("normalize timeline: duration=%d clips=%d err=%v", duration, len(clips), err)
	}
	for i, expectedStart := range []int{0, 500, 0, 2000, 2500} {
		if clips[i]["start_ms"] != expectedStart || clips[i]["track"] != shots[i].Track {
			t.Errorf("track %d lost timing or kind: %+v", i, clips[i])
		}
	}
	if clips[0]["duration_ms"] != 2000 || clips[0]["source_duration_ms"] != 4000 || clips[3]["duration_ms"] != 1000 || clips[3]["source_duration_ms"] != 500 {
		t.Fatalf("short/long source duration replaced editing target: %+v %+v", clips[0], clips[3])
	}
	if clips[1]["storage_key"] == nil || clips[1]["volume"] != 0.75 || clips[1]["duration_ms"] != 3000 {
		t.Fatalf("audio-only take or tail clipping contract was changed: %+v", clips[1])
	}
	if clips[1]["params"].(map[string]any)["custom"] != "keep" || clips[2]["position"] != "top-right" || clips[2]["opacity"] != 0.5 || clips[0]["volume"] != float64(1) || clips[0]["position"] != "center" {
		t.Fatalf("normalized fields/defaults/custom params were lost: %+v", clips)
	}
}

func TestTimelineParamsRejectInvalidTypesRangesAndNonFiniteNumbers(t *testing.T) {
	t.Parallel()
	cases := []map[string]any{
		{"start_ms": -1}, {"start_ms": 1.5}, {"start_ms": "100"}, {"start_ms": true}, {"start_ms": nil},
		{"start_ms": math.NaN()}, {"start_ms": math.Inf(1)}, {"start_ms": 600001},
		{"volume": -0.01}, {"volume": 4.01}, {"volume": "1"}, {"volume": math.NaN()},
		{"opacity": -0.01}, {"opacity": 1.01}, {"opacity": false}, {"opacity": math.Inf(-1)},
		{"position": "../overlay"}, {"position": ""}, {"position": []string{"center"}},
		{"custom": math.NaN()},
	}
	for _, params := range cases {
		if _, err := marshalShotParams(params); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("invalid params accepted: %#v err=%v", params, err)
		}
	}
	if _, err := marshalShotParams(map[string]any{"start_ms": json.Number("100"), "volume": float32(4), "opacity": 0}); err != nil {
		t.Fatalf("valid finite boundary values rejected: %v", err)
	}
}

func TestTimelineRejectsOverlapAndOutOfBounds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		shots []ProjectShot
	}{
		{"overlap", []ProjectShot{timelineTestShot("V1", TrackVideo, 2000, `{}`), timelineTestShot("V2", TrackVideo, 1000, `{"start_ms":1000}`)}},
		{"video_too_long", []ProjectShot{timelineTestShot("V1", TrackVideo, 60001, `{}`)}},
		{"video_too_short", []ProjectShot{timelineTestShot("V1", TrackVideo, 499, `{}`)}},
		{"timeline_too_long", []ProjectShot{timelineTestShot("V1", TrackVideo, 60000, `{"start_ms":540001}`)}},
		{"aux_at_end", []ProjectShot{timelineTestShot("V1", TrackVideo, 1000, `{}`), timelineTestShot("A1", TrackVoice, 500, `{"start_ms":1000}`)}},
		{"no_video", []ProjectShot{timelineTestShot("A1", TrackVoice, 1000, `{}`)}},
		{"invalid_track", []ProjectShot{timelineTestShot("V1", "unexpected", 1000, `{}`)}},
		{"non_object_params", []ProjectShot{timelineTestShot("V1", TrackVideo, 1000, `[]`)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, _, err := normalizeTimeline(tc.shots, nil); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("invalid timeline accepted: %v", err)
			}
		})
	}
	gap := []ProjectShot{timelineTestShot("V1", TrackVideo, 1000, `{}`), timelineTestShot("V2", TrackVideo, 1000, `{"start_ms":3000}`)}
	if clips, duration, err := normalizeTimeline(gap, nil); err != nil || duration != 4000 || clips[1]["start_ms"] != 3000 {
		t.Fatalf("gap timing lost: %+v %d %v", clips, duration, err)
	}
	if _, duration, err := normalizeTimeline([]ProjectShot{timelineTestShot("V1", TrackVideo, 60000, `{"start_ms":540000}`)}, nil); err != nil || duration != maxTimelineMs {
		t.Fatalf("maximum timeline boundary rejected: %d %v", duration, err)
	}
}

func TestTimelineLimitsConcurrentClipGraphInputs(t *testing.T) {
	t.Parallel()
	shots := make([]ProjectShot, maxTimelineClips)
	for i := range shots {
		shots[i] = timelineTestShot(fmt.Sprintf("S%d", i), TrackOverlay, 500, `{}`)
	}
	shots[0].Track = TrackVideo
	if _, _, err := normalizeTimeline(shots, nil); err != nil {
		t.Fatalf("128-clip graph boundary rejected: %v", err)
	}
	shots = append(shots, timelineTestShot("one_more", TrackOverlay, 500, `{}`))
	if _, _, err := normalizeTimeline(shots, nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unbounded overlay graph accepted: %v", err)
	}
}
