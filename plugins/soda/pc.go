package soda

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/liuran001/MusicBot-Go/bot/platform"
)

// Public API contracts from guohuiyuan/music-lib (095a3b9 and 02402db).
// Search uses the upstream unsigned request profile; track details use H5.
const sodaSearchUserAgent = "com.luna.music/100198030 (Linux; U; Android 15; zh_CN_#Hans; ABR-AL80; Build/V417IR;tt-ok/3.12.13.19)"

func (c *Client) getLunaJSON(ctx context.Context, path string, query url.Values) ([]byte, error) {
	params := sodaSearchParams()
	params.Set("count", "20")
	for _, key := range []string{"q", "cursor", "count"} {
		if query.Has(key) {
			params.Set(key, query.Get(key))
		}
	}
	rawURL := "https://api.qishui.com" + path + "?" + params.Encode()
	// Phone identity: the desktop login must not appear here.
	body, err := c.accountRequest(ctx, http.MethodGet, rawURL, map[string]string{
		"User-Agent":   sodaSearchUserAgent,
		"Accept":       "application/json, text/plain, */*",
		"Content-Type": "application/json; charset=UTF-8",
	}, "", nil)
	if err != nil {
		return nil, err
	}
	if err := checkSodaAPIResponse(body); err != nil {
		return nil, err
	}
	return body, nil
}

func (c *Client) getPCPlaylistJSON(ctx context.Context, query url.Values) ([]byte, error) {
	cookie := c.desktopCookie()
	body, err := c.requestPCPlaylist(ctx, query, cookie)
	if err == nil {
		err = checkSodaAPIResponse(body)
	}
	// Cookies of other clients are forbidden here (1000006), and an expired login
	// is no reason to refuse a public playlist.
	var apiErr *sodaAPIError
	if cookie != "" && (sodaLoginRejected(err) || errors.As(err, &apiErr) && apiErr.Code == 1000006 && apiErr.field == "status_code") {
		if body, err = c.requestPCPlaylist(ctx, query, ""); err == nil {
			err = checkSodaAPIResponse(body)
		}
	}
	if err != nil {
		return nil, err
	}
	return body, nil
}

func (c *Client) requestPCPlaylist(ctx context.Context, query url.Values, cookie string) ([]byte, error) {
	common := sodaPCParams(c.pcDevice())
	params := sodaPCParams(c.pcDevice())
	for _, key := range []string{"playlist_id", "cursor", "count"} {
		params.Set(key, query.Get(key))
	}
	body, err := c.accountRequest(ctx, http.MethodGet, sodaAPIHost+"/luna/pc/playlist/detail?"+params.Encode(), sodaPCHeaders(cookie, nil), cookie, nil)
	if err != nil || cookie == "" || len(bytes.TrimSpace(body)) > 0 {
		return body, err
	}
	// Logged in, this endpoint may answer with an empty body; the phone path then
	// works with the desktop identity.
	count, _ := strconv.Atoi(query.Get("count"))
	payload, err := json.Marshal(struct {
		PlaylistID string `json:"playlist_id"`
		Cursor     string `json:"cursor"`
		Count      int    `json:"count"`
	}{query.Get("playlist_id"), query.Get("cursor"), count})
	if err != nil {
		return nil, err
	}
	return c.accountRequest(ctx, http.MethodPost, sodaAPIHost+"/luna/playlist/detail?"+common.Encode(), sodaPCHeaders(cookie, payload), cookie, payload)
}

// fetchTrackWeb reads the public H5 page data. It needs no login, so the account
// cookie stays out of it.
func (c *Client) fetchTrackWeb(ctx context.Context, trackID string) (*sodaTrackV2Response, error) {
	trackID = strings.TrimSpace(trackID)
	if trackID == "" {
		return nil, platform.NewNotFoundError("soda", "track", trackID)
	}
	params := url.Values{"device_platform": {"web"}, "track_id": {trackID}}
	body, err := c.accountRequest(ctx, http.MethodGet, sodaAPIHost+"/luna/h5/seo_track?"+params.Encode(), map[string]string{
		"User-Agent": sodaUserAgent,
		"Accept":     "application/json, text/plain, */*",
		"Referer":    sodaAPIHost + "/",
	}, "", nil)
	if err != nil {
		return nil, err
	}
	if err := checkSodaAPIResponse(body); err != nil {
		return nil, err
	}
	var payload struct {
		sodaTrackV2Response
		SEOTrack struct {
			Track sodaTrack `json:"track"`
			Lyric struct {
				Content string `json:"content"`
			} `json:"lyric"`
		} `json:"seo_track"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("soda: parse seo_track response: %w", err)
	}
	if strings.TrimSpace(payload.SEOTrack.Track.ID) == "" {
		return nil, platform.NewNotFoundError("soda", "track", trackID)
	}
	payload.TrackInfo = payload.SEOTrack.Track
	payload.Track = payload.SEOTrack.Track
	if strings.TrimSpace(payload.Lyric.Content) == "" {
		payload.Lyric.Content = payload.SEOTrack.Lyric.Content
	}
	return &payload.sodaTrackV2Response, nil
}

func checkSodaAPIResponse(body []byte) error {
	if len(strings.TrimSpace(string(body))) == 0 {
		return fmt.Errorf("soda: empty API response")
	}
	var status struct {
		Code int `json:"status_code"`
		Info struct {
			Code int `json:"code"`
		} `json:"status_info"`
	}
	if err := json.Unmarshal(body, &status); err != nil {
		return fmt.Errorf("soda: invalid API response: %w", err)
	}
	if status.Code != 0 {
		return &sodaAPIError{Code: status.Code, field: "status_code"}
	}
	if status.Info.Code != 0 {
		return &sodaAPIError{Code: status.Info.Code, field: "status_info.code"}
	}
	return nil
}

func sodaSearchParams() url.Values {
	params := url.Values{}
	values := map[string]string{
		"device_platform":              "android",
		"os":                           "android",
		"ssmix":                        "a",
		"cdid":                         "46556f98-1720-4248-83da-62b74b60b46a",
		"channel":                      "xiaomi_8478_64",
		"aid":                          sodaAid,
		"app_name":                     "luna",
		"version_code":                 "100198030",
		"version_name":                 "19.8.0",
		"manifest_version_code":        "100198030",
		"update_version_code":          "100198030",
		"resolution":                   "1080*1920",
		"dpi":                          "480",
		"device_type":                  "ABR-AL80",
		"device_brand":                 "HUAWEI",
		"language":                     "zh",
		"os_api":                       "35",
		"os_version":                   "15",
		"ac":                           "wifi",
		"device_model":                 "ABR-AL80",
		"save_power":                   "0",
		"font_size":                    "1.00",
		"luna_first_launch_apk_type":   "normal_apk",
		"diversion_channel_name":       "xiaomi_8478_64",
		"is_car_play":                  "0",
		"battery":                      "0.99",
		"network_speed":                "10156",
		"hybrid_version_code":          "100198030",
		"tz_name":                      "Asia/Shanghai",
		"tz_offset":                    "28800",
		"luna_register_time":           "1784311292",
		"diversion_category_level_two": "Xiaomi%E5%95%86%E5%BA%97-%E8%87%AA%E7%84%B6",
		"package":                      "com.luna.music",
		"charge":                       "0",
		"luna_apk_type":                "normal_apk",
		"output_device_type":           "Phone",
		"volume":                       "1.00",
		"brightness":                   "0.08",
		"need_personal_recommend":      "1",
		"is_teen_mode":                 "0",
		"sim_region":                   "cn",
		"diversion_category_level_one": "%E5%8E%82%E5%95%86%E5%95%86%E5%BA%97-%E8%87%AA%E7%84%B6",
		"android_device_type":          "default",
		"iid":                          "2204957404569386",
		"device_id":                    "2204957404565290",
		"_rticket":                     strconv.FormatInt(time.Now().UnixMilli(), 10),
	}
	for key, value := range values {
		params.Set(key, value)
	}
	return params
}

// Signed media URLs must not surface query credentials in logs or user errors.
func redactSodaURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "[invalid URL]"
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	parsed.User = nil
	return parsed.String()
}

func redactSodaRequestError(err error) error {
	var requestError *url.Error
	if errors.As(err, &requestError) {
		safe := *requestError
		safe.URL = redactSodaURL(requestError.URL)
		return &safe
	}
	return err
}
