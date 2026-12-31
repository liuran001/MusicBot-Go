package applemusic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

const storefrontRetryInterval = time.Minute

// songLinkQuery asks for the artists and albums of every song in a response.
// Apple only expands them through include[songs]; a plain include applies to
// the requested resource itself. The fields keep each expanded record small.
func songLinkQuery(language string) url.Values {
	query := url.Values{}
	query.Set("include[songs]", "artists,albums")
	query.Set("fields[artists]", "name,artwork,url")
	query.Set("fields[albums]", "name,artwork,url,artistName,releaseDate,trackCount")
	query.Set("l", language)
	return query
}

func catalogURL(storefront, path string, query url.Values) string {
	return fmt.Sprintf("%s/v1/catalog/%s/%s?%s", appleMusicBaseURL, url.PathEscape(storefront), path, query.Encode())
}

// region returns the storefront and language for a request, matching the
// storefront to the signed-in account first: lyrics and some other endpoints
// only answer for the account's own storefront.
func (c *Client) region(ctx context.Context) (storefront, language string) {
	c.detectStorefront(ctx, c.userToken(ctx))
	c.accountMu.RLock()
	defer c.accountMu.RUnlock()
	return c.storefront, c.language
}

func (c *Client) detectStorefront(ctx context.Context, token string) {
	if token == "" || !c.storefrontDetectionDue(token) {
		return
	}
	c.detectMu.Lock()
	defer c.detectMu.Unlock()
	if !c.storefrontDetectionDue(token) {
		return
	}
	info, err := c.fetchStorefrontInfo(ctx, token)
	if err != nil {
		if c.logger != nil {
			c.logger.Debug("applemusic: storefront auto-detect failed", "error", err)
		}
		if ctx.Err() != nil {
			return
		}
		c.accountMu.Lock()
		defer c.accountMu.Unlock()
		if errors.Is(err, platform.ErrAuthRequired) {
			c.storefrontToken = token // rejected: asking again cannot help
		} else {
			c.storefrontRetryAt = time.Now().Add(storefrontRetryInterval)
		}
		return
	}
	c.applyStorefront(token, info)
}

func (c *Client) storefrontDetectionDue(token string) bool {
	c.accountMu.RLock()
	defer c.accountMu.RUnlock()
	return c.storefrontToken != token && !time.Now().Before(c.storefrontRetryAt)
}

func (c *Client) applyStorefront(token string, info *storefrontInfo) {
	c.accountMu.Lock()
	defer c.accountMu.Unlock()
	c.storefrontToken = token
	c.storefrontRetryAt = time.Time{}
	if info.ID == "" || info.ID == c.storefront {
		return
	}
	if c.logger != nil {
		c.logger.Info("applemusic: auto-detected storefront",
			"configured", c.storefront, "detected", info.ID, "name", info.Name)
	}
	c.storefront = info.ID
	// An explicitly configured language is always honored.
	if !c.languageExplicit && info.DefaultLang != "" {
		c.language = info.DefaultLang
	}
}

func (c *Client) fetchCatalog(ctx context.Context, requestURL string) (*appleMusicResponse, error) {
	body, err := c.doRequest(ctx, requestURL)
	if err != nil {
		return nil, err
	}
	var resp appleMusicResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("applemusic: parse catalog response: %w", err)
	}
	return &resp, nil
}

// allTracks follows the next links of an album's or playlist's track list.
// Apple returns at most 100 tracks (300 for albums) at a time.
func (c *Client) allTracks(ctx context.Context, resource appleMusicResource, language string) ([]platform.Track, error) {
	if resource.Relationships == nil || resource.Relationships.Tracks == nil {
		return nil, nil
	}
	list := resource.Relationships.Tracks
	tracks := make([]platform.Track, 0, len(list.Data))
	add := func(items []appleMusicResource) {
		for _, item := range items {
			tracks = append(tracks, convertSong(item))
		}
	}
	add(list.Data)
	seen := make(map[string]struct{})
	for next := list.Next; next != ""; {
		if _, repeated := seen[next]; repeated {
			return nil, fmt.Errorf("applemusic: track list repeated a page link")
		}
		seen[next] = struct{}{}
		pageURL, err := nextPageURL(next, songLinkQuery(language))
		if err != nil {
			return nil, err
		}
		page, err := c.fetchCatalog(ctx, pageURL)
		if err != nil {
			return nil, err
		}
		add(page.Data)
		next = page.Next
	}
	return tracks, nil
}

// nextPageURL resolves a next link. Apple's links keep only the offset, so the
// original parameters have to be added again; the account token must never
// follow a link to another host.
func nextPageURL(next string, query url.Values) (string, error) {
	base, err := url.Parse(appleMusicBaseURL)
	if err != nil {
		return "", err
	}
	link, err := base.Parse(next)
	if err != nil || link.Scheme != base.Scheme || link.Host != base.Host || !strings.HasPrefix(link.Path, "/v1/") {
		return "", fmt.Errorf("applemusic: unexpected page link")
	}
	merged := link.Query()
	for key, values := range query {
		merged[key] = values
	}
	link.RawQuery = merged.Encode()
	return link.String(), nil
}
