package recognize

import (
	"context"
	"errors"
)

// ErrNoMatch reports that the audio was processed but matched no known song.
var ErrNoMatch = errors.New("no matching song")

// Result represents a recognition result with platform routing info.
type Result struct {
	Platform string
	TrackID  string
	URL      string
}

// Service defines audio recognition behavior.
type Service interface {
	Start(ctx context.Context) error
	Stop() error
	// Recognize identifies the song in audioData, returning ErrNoMatch when the
	// audio is usable but unknown.
	Recognize(ctx context.Context, audioData []byte) (*Result, error)
}
