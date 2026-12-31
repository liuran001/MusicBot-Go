package kuwo

import (
	"strings"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

// parseCollectionID splits a collection ID into its kind and bare upstream ID.
// Anything without a recognised prefix stays a playlist, preserving the IDs
// that were already in circulation before albums were supported.
func parseCollectionID(rawID string) (kind, id string) {
	rawID = strings.TrimSpace(rawID)
	if rawID == "" {
		return "", ""
	}
	if strings.HasPrefix(rawID, platform.AlbumCollectionPrefix) {
		return "album", strings.TrimSpace(strings.TrimPrefix(rawID, platform.AlbumCollectionPrefix))
	}
	if strings.HasPrefix(rawID, "top:") {
		return "top", strings.TrimSpace(strings.TrimPrefix(rawID, "top:"))
	}
	return "playlist", rawID
}
