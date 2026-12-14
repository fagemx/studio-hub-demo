package project

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"

	"github.com/google/uuid"
)

const (
	maxTimelineClipMs = 60_000
	maxTimelineMs     = 600_000
	maxTimelineClips  = 128
)

var shotKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validateShotKey(key string) error {
	if !shotKeyPattern.MatchString(key) {
		return fmt.Errorf("%w: shot_key must match [A-Za-z0-9_-]{1,64}", ErrInvalidInput)
	}
	return nil
}

func timelineNumber(params map[string]any, name string, fallback, minimum, maximum float64, integer bool) (float64, error) {
	value, exists := params[name]
	if !exists {
		return fallback, nil
	}
	var number float64
	switch value := value.(type) {
	case float64:
		number = value
	case float32:
		number = float64(value)
	case int:
		number = float64(value)
	case int8:
		number = float64(value)
	case int16:
		number = float64(value)
	case int32:
		number = float64(value)
	case int64:
		number = float64(value)
	case uint:
		number = float64(value)
	case uint8:
		number = float64(value)
	case uint16:
		number = float64(value)
	case uint32:
		number = float64(value)
	case uint64:
		number = float64(value)
	case json.Number:
		var err error
		number, err = value.Float64()
		if err != nil {
			return 0, fmt.Errorf("%w: params.%s must be numeric", ErrInvalidInput, name)
		}
	default:
		return 0, fmt.Errorf("%w: params.%s must be numeric", ErrInvalidInput, name)
	}
	if math.IsNaN(number) || math.IsInf(number, 0) || number < minimum || number > maximum || (integer && math.Trunc(number) != number) {
		return 0, fmt.Errorf("%w: params.%s is outside its allowed range or precision", ErrInvalidInput, name)
	}
	return number, nil
}

func timelinePosition(params map[string]any) (string, error) {
	value, exists := params["position"]
	if !exists {
		return "center", nil
	}
	position, ok := value.(string)
	if ok {
		switch position {
		case "top-left", "top-right", "bottom-left", "bottom-right", "center":
			return position, nil
		}
	}
	return "", fmt.Errorf("%w: params.position must be top-left, top-right, bottom-left, bottom-right, or center", ErrInvalidInput)
}

func validateTimelineParams(params map[string]any) error {
	if _, err := timelineNumber(params, "start_ms", 0, 0, maxTimelineMs, true); err != nil {
		return err
	}
	if _, err := timelineNumber(params, "volume", 1, 0, 4, false); err != nil {
		return err
	}
	if _, err := timelineNumber(params, "opacity", 1, 0, 1, false); err != nil {
		return err
	}
	_, err := timelinePosition(params)
	return err
}

func marshalShotParams(params map[string]any) (json.RawMessage, error) {
	if params == nil {
		params = map[string]any{}
	}
	if err := validateTimelineParams(params); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("%w: params must be a finite JSON object", ErrInvalidInput)
	}
	return raw, nil
}

// normalizeTimeline keeps requested clip duration distinct from source duration.
// Auxiliary tracks never extend the video timeline; the renderer trims their tails.
func normalizeTimeline(shots []ProjectShot, takes map[uuid.UUID]ShotTake) ([]map[string]any, int, error) {
	if len(shots) > maxTimelineClips {
		return nil, 0, fmt.Errorf("%w: timeline exceeds 128 clips", ErrInvalidInput)
	}
	clips := make([]map[string]any, 0, len(shots))
	type interval struct{ start, end int }
	var videoIntervals []interval
	timelineEnd := 0
	for _, shot := range shots {
		if err := validateShotKey(shot.ShotKey); err != nil {
			return nil, 0, err
		}
		if shot.DurationMs < 500 || shot.DurationMs > maxTimelineClipMs {
			return nil, 0, fmt.Errorf("%w: clip duration_ms must be 500..60000", ErrInvalidInput)
		}
		switch shot.Track {
		case TrackVideo, TrackVoice, TrackSFX, TrackOverlay:
		default:
			return nil, 0, fmt.Errorf("%w: unsupported timeline track", ErrInvalidInput)
		}
		params := map[string]any{}
		if len(shot.ParamsJSON) != 0 {
			if err := json.Unmarshal(shot.ParamsJSON, &params); err != nil || params == nil {
				return nil, 0, fmt.Errorf("%w: params must be a JSON object", ErrInvalidInput)
			}
		}
		if err := validateTimelineParams(params); err != nil {
			return nil, 0, err
		}
		defaultStart := 0
		if shot.Track == TrackVideo {
			defaultStart = timelineEnd
		}
		start, _ := timelineNumber(params, "start_ms", float64(defaultStart), 0, maxTimelineMs, true)
		volume, _ := timelineNumber(params, "volume", 1, 0, 4, false)
		opacity, _ := timelineNumber(params, "opacity", 1, 0, 1, false)
		position, _ := timelinePosition(params)
		if shot.Track == TrackVideo {
			end := int(start) + shot.DurationMs
			if end > maxTimelineMs {
				return nil, 0, fmt.Errorf("%w: video timeline exceeds 600 seconds", ErrInvalidInput)
			}
			videoIntervals = append(videoIntervals, interval{int(start), end})
			timelineEnd = max(timelineEnd, end)
		}
		clip := map[string]any{
			"shot_id": shot.ID.String(), "shot_key": shot.ShotKey, "shot_title": shot.Title,
			"track": shot.Track, "start_ms": int(start), "duration_ms": shot.DurationMs,
			"volume": volume, "position": position, "opacity": opacity,
			"prompt": shot.Prompt, "narration": shot.Narration, "provider": shot.Provider,
			"params": params,
		}
		if shot.ActiveTakeID != nil {
			if take, ok := takes[*shot.ActiveTakeID]; ok && take.Status == TakeStatusReady && take.StorageKey != "" {
				if take.WorkspaceID != shot.WorkspaceID || take.ProjectID != shot.ProjectID || take.ShotID != shot.ID {
					return nil, 0, fmt.Errorf("%w: active take does not belong to its shot", ErrInvalidInput)
				}
				clip["take_id"] = take.ID.String()
				clip["take_no"] = take.TakeNo
				clip["take_provider"] = take.Provider
				clip["storage_key"] = take.StorageKey
				clip["source_duration_ms"] = take.DurationMs
			}
		}
		clips = append(clips, clip)
	}
	if len(videoIntervals) == 0 {
		return nil, 0, fmt.Errorf("%w: timeline requires at least one video shot", ErrInvalidInput)
	}
	sort.Slice(videoIntervals, func(i, j int) bool { return videoIntervals[i].start < videoIntervals[j].start })
	for i := 1; i < len(videoIntervals); i++ {
		if videoIntervals[i].start < videoIntervals[i-1].end {
			return nil, 0, fmt.Errorf("%w: video clips overlap", ErrInvalidInput)
		}
	}
	for _, clip := range clips {
		if clip["track"] != TrackVideo && clip["start_ms"].(int) >= timelineEnd {
			return nil, 0, fmt.Errorf("%w: auxiliary track starts outside the video timeline", ErrInvalidInput)
		}
	}
	return clips, timelineEnd, nil
}
