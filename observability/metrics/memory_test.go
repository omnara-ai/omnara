package metrics

import (
	"testing"
)

func TestMemoryRecorderListingDuration(t *testing.T) {
	set := New()
	recorder := NewMemoryRecorder(set)
	recorder.StartListing().ObserveDuration()

	body := scrapeMetrics(t, set)
	for _, want := range []string{
		"# TYPE omnara_memory_listing_duration_seconds histogram",
		"omnara_memory_listing_duration_seconds_count 1",
		`omnara_memory_listing_duration_seconds_bucket{le="120"} 1`,
	} {
		requireSample(t, body, want)
	}

	var disabled *MemoryRecorder
	disabled.StartListing().ObserveDuration()
}

func TestMemoryRecorderCleanupDuration(t *testing.T) {
	set := New()
	recorder := NewMemoryRecorder(set)
	recorder.StartCleanup().ObserveDuration()

	body := scrapeMetrics(t, set)
	for _, want := range []string{
		"# TYPE omnara_memory_cleanup_duration_seconds histogram",
		"omnara_memory_cleanup_duration_seconds_count 1",
		`omnara_memory_cleanup_duration_seconds_bucket{le="600"} 1`,
	} {
		requireSample(t, body, want)
	}

	var disabled *MemoryRecorder
	disabled.StartCleanup().ObserveDuration()
}
