// Package jellyfin is a small client for the Jellyfin API (10.9+), always
// acting as one person: their access token (from a password or Quick Connect
// sign-in) or an API key plus the user id it acts for.
package jellyfin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client reaches one Jellyfin server as one person.
type Client struct {
	Base     string
	Token    string // access token or API key ("" before signing in)
	UserID   string // the Jellyfin user every user-scoped call is for
	DeviceID string
	Device   string // shown under Dashboard → Devices
	Version  string
	HTTP     *http.Client
}

// ClientName is how Pocket Watch shows up in Jellyfin.
const ClientName = "Pocket Watch"

// New creates a client.
func New(base, token, userID, deviceID string) *Client {
	return &Client{Base: strings.TrimRight(base, "/"), Token: token, UserID: userID, DeviceID: deviceID, Device: ClientName, Version: "1",
		HTTP: &http.Client{Timeout: 30 * time.Second}}
}

// Authorization is the MediaBrowser header Jellyfin expects.
func (c *Client) Authorization() string {
	q := func(s string) string { return strings.ReplaceAll(s, `"`, "") }
	h := fmt.Sprintf(`MediaBrowser Client="%s", Device="%s", DeviceId="%s", Version="%s"`, ClientName, q(c.Device), q(c.DeviceID), q(c.Version))
	if c.Token != "" {
		h += fmt.Sprintf(`, Token="%s"`, q(c.Token))
	}
	return h
}

// Error is a non-2xx answer.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string {
	switch e.Status {
	case http.StatusUnauthorized:
		return "Jellyfin did not accept the sign-in (it may have been signed out under Dashboard → Devices)"
	case http.StatusForbidden:
		return "Jellyfin refused: this account may not do that"
	case http.StatusNotFound:
		return "not found in Jellyfin"
	}
	if e.Msg != "" {
		return fmt.Sprintf("Jellyfin answered HTTP %d: %s", e.Status, e.Msg)
	}
	return fmt.Sprintf("Jellyfin answered HTTP %d", e.Status)
}

// IsAuth reports a rejected token.
func IsAuth(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == http.StatusUnauthorized
}

// IsNotFound reports a 404 (or an id Jellyfin can't parse).
func IsNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && (e.Status == http.StatusNotFound || e.Status == http.StatusBadRequest)
}

func (c *Client) req(ctx context.Context, method, path string, q url.Values, body any) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := c.Base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	r, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", c.Authorization())
	r.Header.Set("Accept", "application/json")
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	return r, nil
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	r, err := c.req(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	res, err := c.HTTP.Do(r)
	if err != nil {
		return fmt.Errorf("Jellyfin is not reachable: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		msg := strings.TrimSpace(string(b))
		if strings.HasPrefix(msg, "<") || strings.HasPrefix(msg, "{") {
			msg = ""
		}
		return &Error{Status: res.StatusCode, Msg: msg}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// withUser adds userId to a query.
func (c *Client) withUser(q url.Values) url.Values {
	if q == nil {
		q = url.Values{}
	}
	if c.UserID != "" && q.Get("userId") == "" {
		q.Set("userId", c.UserID)
	}
	return q
}

// ---- server and sign-in ----

// PublicInfo is /System/Info/Public.
type PublicInfo struct {
	ServerName string `json:"ServerName"`
	Version    string `json:"Version"`
	ID         string `json:"Id"`
	// false until someone finishes the setup wizard
	StartupWizardCompleted bool `json:"StartupWizardCompleted"`
}

// Public reads the server's name and version (no sign-in needed).
func (c *Client) Public(ctx context.Context) (*PublicInfo, error) {
	var p PublicInfo
	return &p, c.do(ctx, http.MethodGet, "/System/Info/Public", nil, nil, &p)
}

// User is a Jellyfin account.
type User struct {
	ID              string `json:"Id"`
	Name            string `json:"Name"`
	PrimaryImageTag string `json:"PrimaryImageTag"`
	Policy          struct {
		IsAdministrator bool `json:"IsAdministrator"`
		IsDisabled      bool `json:"IsDisabled"`
	} `json:"Policy"`
	Configuration struct {
		AudioLanguagePreference    string `json:"AudioLanguagePreference"`
		SubtitleLanguagePreference string `json:"SubtitleLanguagePreference"`
		SubtitleMode               string `json:"SubtitleMode"`
		PlayDefaultAudioTrack      bool   `json:"PlayDefaultAudioTrack"`
	} `json:"Configuration"`
}

// AuthResult is a sign-in's answer.
type AuthResult struct {
	User        User   `json:"User"`
	AccessToken string `json:"AccessToken"`
}

// AuthenticateByName signs in with a password and returns the token.
func (c *Client) AuthenticateByName(ctx context.Context, user, password string) (*AuthResult, error) {
	var out AuthResult
	if err := c.do(ctx, http.MethodPost, "/Users/AuthenticateByName", nil, map[string]string{"Username": user, "Pw": password}, &out); err != nil {
		var e *Error
		if errors.As(err, &e) && e.Status == http.StatusUnauthorized {
			return nil, errors.New("Jellyfin did not accept that username and password")
		}
		return nil, err
	}
	return &out, nil
}

// QuickConnect is a pending Quick Connect sign-in.
type QuickConnect struct {
	Secret        string `json:"Secret"`
	Code          string `json:"Code"`
	Authenticated bool   `json:"Authenticated"`
}

// QuickConnectEnabled asks whether the server allows Quick Connect.
func (c *Client) QuickConnectEnabled(ctx context.Context) bool {
	var on bool
	return c.do(ctx, http.MethodGet, "/QuickConnect/Enabled", nil, nil, &on) == nil && on
}

// QuickConnectInitiate starts a Quick Connect sign-in: the person types the
// code into a Jellyfin app they are signed in to.
func (c *Client) QuickConnectInitiate(ctx context.Context) (*QuickConnect, error) {
	var out QuickConnect
	return &out, c.do(ctx, http.MethodPost, "/QuickConnect/Initiate", nil, nil, &out)
}

// QuickConnectState reports whether the code was approved.
func (c *Client) QuickConnectState(ctx context.Context, secret string) (*QuickConnect, error) {
	var out QuickConnect
	return &out, c.do(ctx, http.MethodGet, "/QuickConnect/Connect", url.Values{"secret": {secret}}, nil, &out)
}

// AuthenticateWithQuickConnect turns an approved code into a token.
func (c *Client) AuthenticateWithQuickConnect(ctx context.Context, secret string) (*AuthResult, error) {
	var out AuthResult
	return &out, c.do(ctx, http.MethodPost, "/Users/AuthenticateWithQuickConnect", nil, map[string]string{"Secret": secret}, &out)
}

// Logout ends the session the token belongs to.
func (c *Client) Logout(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/Sessions/Logout", nil, nil, nil)
}

// Me is the account the client acts for.
func (c *Client) Me(ctx context.Context) (*User, error) {
	var u User
	if c.UserID != "" {
		return &u, c.do(ctx, http.MethodGet, "/Users/"+url.PathEscape(c.UserID), nil, nil, &u)
	}
	return &u, c.do(ctx, http.MethodGet, "/Users/Me", nil, nil, &u)
}

// Users lists the accounts (an API key or an administrator's token only).
func (c *Client) Users(ctx context.Context) ([]User, error) {
	var out []User
	return out, c.do(ctx, http.MethodGet, "/Users", nil, nil, &out)
}

// ---- setting up a new server (the Jellyfin that comes with Pocket Watch) ----

type step struct {
	method, path string
	body         any
}

func (c *Client) steps(ctx context.Context, steps []step) error {
	for _, st := range steps {
		if err := c.do(ctx, st.method, st.path, nil, st.body, nil); err != nil {
			return fmt.Errorf("%s: %w", st.path, err)
		}
	}
	return nil
}

// StartupBegin is the setup wizard's first page: the language, and the first
// account made. Jellyfin refuses it once the wizard is done, so it also proves
// the server is a fresh one.
func (c *Client) StartupBegin(ctx context.Context) error {
	return c.steps(ctx, []step{
		{http.MethodPost, "/Startup/Configuration", map[string]string{"ServerName": "Pocket Watch", "UICulture": "en-US", "MetadataCountryCode": "US", "PreferredMetadataLanguage": "en"}},
		{http.MethodGet, "/Startup/User", nil},
	})
}

// StartupFinish names the first account (an administrator), allows remote
// access and closes the wizard.
func (c *Client) StartupFinish(ctx context.Context, name, password string) error {
	return c.steps(ctx, []step{
		{http.MethodPost, "/Startup/User", map[string]string{"Name": name, "Password": password}},
		// other containers and phones are "remote" to Jellyfin
		{http.MethodPost, "/Startup/RemoteAccess", map[string]bool{"EnableRemoteAccess": true, "EnableAutomaticPortMapping": false}},
		{http.MethodPost, "/Startup/Complete", nil},
	})
}

// CreateAPIKey makes an API key named app (an administrator only) and returns it.
func (c *Client) CreateAPIKey(ctx context.Context, app string) (string, error) {
	if err := c.do(ctx, http.MethodPost, "/Auth/Keys", url.Values{"app": {app}}, nil, nil); err != nil {
		return "", err
	}
	var out struct {
		Items []struct {
			AccessToken string `json:"AccessToken"`
			AppName     string `json:"AppName"`
			DateCreated string `json:"DateCreated"`
		} `json:"Items"`
	}
	if err := c.do(ctx, http.MethodGet, "/Auth/Keys", nil, nil, &out); err != nil {
		return "", err
	}
	key, newest := "", ""
	for _, k := range out.Items {
		if k.AppName == app && k.DateCreated >= newest {
			key, newest = k.AccessToken, k.DateCreated
		}
	}
	if key == "" {
		return "", errors.New("Jellyfin made no API key")
	}
	return key, nil
}

// CreateUser adds an account (an administrator or API key only).
func (c *Client) CreateUser(ctx context.Context, name, password string) (*User, error) {
	var u User
	return &u, c.do(ctx, http.MethodPost, "/Users/New", nil, map[string]string{"Name": name, "Password": password}, &u)
}

// VirtualFolder is one library.
type VirtualFolder struct {
	Name           string   `json:"Name"`
	CollectionType string   `json:"CollectionType"`
	Locations      []string `json:"Locations"`
}

// VirtualFolders lists the libraries.
func (c *Client) VirtualFolders(ctx context.Context) ([]VirtualFolder, error) {
	var out []VirtualFolder
	return out, c.do(ctx, http.MethodGet, "/Library/VirtualFolders", nil, nil, &out)
}

// AddVirtualFolder adds a library over one folder (as Jellyfin sees it) and scans it.
func (c *Client) AddVirtualFolder(ctx context.Context, name, collectionType, path string) error {
	q := url.Values{"name": {name}, "collectionType": {collectionType}, "paths": {path}, "refreshLibrary": {"true"}}
	return c.do(ctx, http.MethodPost, "/Library/VirtualFolders", q, map[string]any{"LibraryOptions": map[string]any{"EnableRealtimeMonitor": true}}, nil)
}

// ScanEvery makes the library scan (the "Scan Media Library" task) run every d,
// in place of its triggers.
func (c *Client) ScanEvery(ctx context.Context, d time.Duration) error {
	var tasks []struct {
		ID  string `json:"Id"`
		Key string `json:"Key"`
	}
	if err := c.do(ctx, http.MethodGet, "/ScheduledTasks", nil, nil, &tasks); err != nil {
		return err
	}
	for _, t := range tasks {
		if t.Key == "RefreshLibrary" {
			return c.do(ctx, http.MethodPost, "/ScheduledTasks/"+url.PathEscape(t.ID)+"/Triggers", nil,
				[]map[string]any{{"Type": "IntervalTrigger", "IntervalTicks": d.Nanoseconds() / 100}}, nil)
		}
	}
	return errors.New("Jellyfin has no library scan task")
}

// ScanLibrary starts a library scan now.
func (c *Client) ScanLibrary(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "/Library/Refresh", nil, nil, nil)
}

// ---- items ----

// UserData is a person's state for one item.
type UserData struct {
	PlaybackPositionTicks int64    `json:"PlaybackPositionTicks"`
	PlayCount             int      `json:"PlayCount"`
	IsFavorite            bool     `json:"IsFavorite"`
	Played                bool     `json:"Played"`
	Key                   string   `json:"Key"`
	ItemID                string   `json:"ItemId"`
	LastPlayedDate        string   `json:"LastPlayedDate,omitempty"`
	PlayedPercentage      *float64 `json:"PlayedPercentage,omitempty"`
	UnplayedItemCount     *int     `json:"UnplayedItemCount,omitempty"`
}

// MediaStream is one video, audio or subtitle stream.
type MediaStream struct {
	Index                    int     `json:"Index"`
	Type                     string  `json:"Type"` // Video | Audio | Subtitle | EmbeddedImage
	Codec                    string  `json:"Codec,omitempty"`
	Language                 string  `json:"Language,omitempty"`
	Title                    string  `json:"Title,omitempty"`
	DisplayTitle             string  `json:"DisplayTitle,omitempty"`
	IsInterlaced             bool    `json:"IsInterlaced"`
	IsDefault                bool    `json:"IsDefault"`
	IsForced                 bool    `json:"IsForced"`
	IsExternal               bool    `json:"IsExternal"`
	IsTextSubtitleStream     bool    `json:"IsTextSubtitleStream"`
	SupportsExternalStream   bool    `json:"SupportsExternalStream"`
	IsHearingImpaired        bool    `json:"IsHearingImpaired"`
	IsOriginal               bool    `json:"IsOriginal"`
	Width                    int     `json:"Width,omitempty"`
	Height                   int     `json:"Height,omitempty"`
	Channels                 int     `json:"Channels,omitempty"`
	ChannelLayout            string  `json:"ChannelLayout,omitempty"`
	BitRate                  int64   `json:"BitRate,omitempty"`
	VideoRange               string  `json:"VideoRange"`
	VideoRangeType           string  `json:"VideoRangeType"`
	AudioSpatialFormat       string  `json:"AudioSpatialFormat"`
	RealFrameRate            float64 `json:"RealFrameRate,omitempty"`
	DeliveryMethod           string  `json:"DeliveryMethod,omitempty"`
	DeliveryURL              string  `json:"DeliveryUrl,omitempty"`
	Path                     string  `json:"Path,omitempty"` // external subtitle files
	LocalizedUndefined       string  `json:"LocalizedUndefined,omitempty"`
	LocalizedDefault         string  `json:"LocalizedDefault,omitempty"`
	LocalizedForced          string  `json:"LocalizedForced,omitempty"`
	LocalizedExternal        string  `json:"LocalizedExternal,omitempty"`
	LocalizedHearingImpaired string  `json:"LocalizedHearingImpaired,omitempty"`
}

// MediaSource is one playable version of an item.
type MediaSource struct {
	Protocol                            string        `json:"Protocol"`
	ID                                  string        `json:"Id"`
	Path                                string        `json:"Path,omitempty"`
	Type                                string        `json:"Type"`
	Container                           string        `json:"Container,omitempty"`
	Size                                int64         `json:"Size,omitempty"`
	Name                                string        `json:"Name,omitempty"`
	IsRemote                            bool          `json:"IsRemote"`
	ETag                                string        `json:"ETag,omitempty"`
	RunTimeTicks                        int64         `json:"RunTimeTicks,omitempty"`
	ReadAtNativeFramerate               bool          `json:"ReadAtNativeFramerate"`
	IgnoreDts                           bool          `json:"IgnoreDts"`
	IgnoreIndex                         bool          `json:"IgnoreIndex"`
	GenPtsInput                         bool          `json:"GenPtsInput"`
	SupportsTranscoding                 bool          `json:"SupportsTranscoding"`
	SupportsDirectStream                bool          `json:"SupportsDirectStream"`
	SupportsDirectPlay                  bool          `json:"SupportsDirectPlay"`
	IsInfiniteStream                    bool          `json:"IsInfiniteStream"`
	UseMostCompatibleTranscodingProfile bool          `json:"UseMostCompatibleTranscodingProfile"`
	RequiresOpening                     bool          `json:"RequiresOpening"`
	RequiresClosing                     bool          `json:"RequiresClosing"`
	RequiresLooping                     bool          `json:"RequiresLooping"`
	SupportsProbing                     bool          `json:"SupportsProbing"`
	Bitrate                             int64         `json:"Bitrate,omitempty"`
	MediaStreams                        []MediaStream `json:"MediaStreams"`
	TranscodingURL                      string        `json:"TranscodingUrl,omitempty"`
	TranscodingSubProtocol              string        `json:"TranscodingSubProtocol"`
	TranscodingContainer                string        `json:"TranscodingContainer,omitempty"`
	DefaultAudioStreamIndex             *int          `json:"DefaultAudioStreamIndex,omitempty"`
	DefaultSubtitleStreamIndex          *int          `json:"DefaultSubtitleStreamIndex,omitempty"`
	HasSegments                         bool          `json:"HasSegments"`
}

// NameID is a studio or a genre item.
type NameID struct {
	Name string `json:"Name"`
	ID   string `json:"Id"`
}

// Person is cast or crew.
type Person struct {
	Name            string `json:"Name"`
	ID              string `json:"Id"`
	Role            string `json:"Role"`
	Type            string `json:"Type"`
	PrimaryImageTag string `json:"PrimaryImageTag"`
}

// Chapter is a chapter mark.
type Chapter struct {
	StartPositionTicks int64  `json:"StartPositionTicks"`
	Name               string `json:"Name,omitempty"`
	ImageTag           string `json:"ImageTag,omitempty"`
	ImageDateModified  string `json:"ImageDateModified"`
}

// Trickplay describes one width of seek-preview tiles.
type Trickplay struct {
	Width          int `json:"Width"`
	Height         int `json:"Height"`
	TileWidth      int `json:"TileWidth"`
	TileHeight     int `json:"TileHeight"`
	ThumbnailCount int `json:"ThumbnailCount"`
	Interval       int `json:"Interval"`
	Bandwidth      int `json:"Bandwidth"`
}

// Item is the part of BaseItemDto Pocket Watch uses.
type Item struct {
	ID                      string                          `json:"Id"`
	Name                    string                          `json:"Name"`
	OriginalTitle           string                          `json:"OriginalTitle,omitempty"`
	SortName                string                          `json:"SortName,omitempty"`
	Type                    string                          `json:"Type"`      // Movie | Series | Season | Episode | BoxSet | Person | CollectionFolder …
	MediaType               string                          `json:"MediaType"` // Video | Unknown
	IsFolder                bool                            `json:"IsFolder"`
	CollectionType          string                          `json:"CollectionType,omitempty"`
	LocationType            string                          `json:"LocationType,omitempty"` // Virtual = missing episode
	ProductionYear          int                             `json:"ProductionYear,omitempty"`
	PremiereDate            string                          `json:"PremiereDate,omitempty"`
	EndDate                 string                          `json:"EndDate,omitempty"`
	DateCreated             string                          `json:"DateCreated,omitempty"`
	Status                  string                          `json:"Status,omitempty"` // Continuing | Ended
	OfficialRating          string                          `json:"OfficialRating,omitempty"`
	CommunityRating         float64                         `json:"CommunityRating,omitempty"`
	CriticRating            float64                         `json:"CriticRating,omitempty"`
	RunTimeTicks            int64                           `json:"RunTimeTicks,omitempty"`
	Overview                string                          `json:"Overview,omitempty"`
	Taglines                []string                        `json:"Taglines,omitempty"`
	Genres                  []string                        `json:"Genres,omitempty"`
	GenreItems              []NameID                        `json:"GenreItems,omitempty"`
	Studios                 []NameID                        `json:"Studios,omitempty"`
	People                  []Person                        `json:"People,omitempty"`
	ProviderIDs             map[string]string               `json:"ProviderIds,omitempty"`
	SeriesID                string                          `json:"SeriesId,omitempty"`
	SeriesName              string                          `json:"SeriesName,omitempty"`
	SeasonID                string                          `json:"SeasonId,omitempty"`
	SeasonName              string                          `json:"SeasonName,omitempty"`
	IndexNumber             *int                            `json:"IndexNumber,omitempty"`
	IndexNumberEnd          *int                            `json:"IndexNumberEnd,omitempty"`
	ParentIndexNumber       *int                            `json:"ParentIndexNumber,omitempty"`
	ChildCount              int                             `json:"ChildCount,omitempty"`
	RecursiveItemCount      int                             `json:"RecursiveItemCount,omitempty"`
	ImageTags               map[string]string               `json:"ImageTags,omitempty"`
	BackdropImageTags       []string                        `json:"BackdropImageTags,omitempty"`
	ParentBackdropItemID    string                          `json:"ParentBackdropItemId,omitempty"`
	ParentBackdropImageTags []string                        `json:"ParentBackdropImageTags,omitempty"`
	ParentThumbItemID       string                          `json:"ParentThumbItemId,omitempty"`
	ParentThumbImageTag     string                          `json:"ParentThumbImageTag,omitempty"`
	ParentLogoItemID        string                          `json:"ParentLogoItemId,omitempty"`
	ParentLogoImageTag      string                          `json:"ParentLogoImageTag,omitempty"`
	SeriesPrimaryImageTag   string                          `json:"SeriesPrimaryImageTag,omitempty"`
	PrimaryImageAspectRatio float64                         `json:"PrimaryImageAspectRatio,omitempty"`
	UserData                *UserData                       `json:"UserData,omitempty"`
	MediaSources            []MediaSource                   `json:"MediaSources,omitempty"`
	Chapters                []Chapter                       `json:"Chapters,omitempty"`
	RemoteTrailers          []struct{ URL, Name string }    `json:"RemoteTrailers,omitempty"`
	LocalTrailerCount       int                             `json:"LocalTrailerCount,omitempty"`
	Trickplay               map[string]map[string]Trickplay `json:"Trickplay,omitempty"`
	AirDays                 []string                        `json:"AirDays,omitempty"`
	AirTime                 string                          `json:"AirTime,omitempty"`
}

// Ticks per second.
const Ticks = 10_000_000

// Items is a page of items.
type Items struct {
	Items            []Item `json:"Items"`
	TotalRecordCount int    `json:"TotalRecordCount"`
	StartIndex       int    `json:"StartIndex"`
}

// ListFields is what list views ask for.
const ListFields = "PrimaryImageAspectRatio,Genres,ProductionYear,PremiereDate,DateCreated,OfficialRating,CommunityRating,Overview,ProviderIds,ParentId,ChildCount,RecursiveItemCount,MediaSourceCount"

// Items queries the person's library.
func (c *Client) Items(ctx context.Context, q url.Values) (*Items, error) {
	var out Items
	q = c.withUser(q)
	if q.Get("Fields") == "" {
		q.Set("Fields", ListFields)
	}
	if q.Get("EnableImageTypes") == "" {
		q.Set("EnableImageTypes", "Primary,Backdrop,Thumb,Logo")
		q.Set("ImageTypeLimit", "1")
	}
	return &out, c.do(ctx, http.MethodGet, "/Items", q, nil, &out)
}

// DeleteItem deletes an item and its files (the account must be allowed to delete media).
func (c *Client) DeleteItem(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/Items/"+url.PathEscape(id), nil, nil, nil)
}

// Item reads one item with everything about it.
func (c *Client) Item(ctx context.Context, id string) (*Item, error) {
	var it Item
	return &it, c.do(ctx, http.MethodGet, "/Items/"+url.PathEscape(id), c.withUser(nil), nil, &it)
}

// Resume lists what the person stopped in the middle of.
func (c *Client) Resume(ctx context.Context, limit int) (*Items, error) {
	var out Items
	q := c.withUser(url.Values{"Limit": {fmt.Sprint(limit)}, "MediaTypes": {"Video"}, "Fields": {ListFields}, "EnableImageTypes": {"Primary,Backdrop,Thumb,Logo"}, "ImageTypeLimit": {"1"}, "EnableTotalRecordCount": {"false"}})
	return &out, c.do(ctx, http.MethodGet, "/UserItems/Resume", q, nil, &out)
}

// NextUp lists the next episode of each show the person is watching (or of one show).
func (c *Client) NextUp(ctx context.Context, seriesID string, limit int, rewatching bool) (*Items, error) {
	var out Items
	q := c.withUser(url.Values{"Limit": {fmt.Sprint(limit)}, "Fields": {ListFields}, "EnableImageTypes": {"Primary,Backdrop,Thumb,Logo"}, "ImageTypeLimit": {"1"},
		"EnableResumable": {"false"}, "EnableRewatching": {fmt.Sprint(rewatching)}, "EnableTotalRecordCount": {"false"}})
	if seriesID != "" {
		q.Set("SeriesId", seriesID)
	}
	return &out, c.do(ctx, http.MethodGet, "/Shows/NextUp", q, nil, &out)
}

// Latest lists what was added most recently (episodes grouped by show).
func (c *Client) Latest(ctx context.Context, types string, limit int) ([]Item, error) {
	var out []Item
	q := c.withUser(url.Values{"Limit": {fmt.Sprint(limit)}, "IncludeItemTypes": {types}, "Fields": {ListFields}, "EnableImageTypes": {"Primary,Backdrop,Thumb,Logo"}, "ImageTypeLimit": {"1"}, "GroupItems": {"true"}})
	return out, c.do(ctx, http.MethodGet, "/Items/Latest", q, nil, &out)
}

// Seasons lists a show's seasons.
func (c *Client) Seasons(ctx context.Context, seriesID string) (*Items, error) {
	var out Items
	q := c.withUser(url.Values{"Fields": {"ChildCount,RecursiveItemCount,PremiereDate,Overview"}, "EnableImageTypes": {"Primary"}})
	return &out, c.do(ctx, http.MethodGet, "/Shows/"+url.PathEscape(seriesID)+"/Seasons", q, nil, &out)
}

// Episodes lists a season's episodes (or the whole show's).
func (c *Client) Episodes(ctx context.Context, seriesID, seasonID string) (*Items, error) {
	var out Items
	q := c.withUser(url.Values{"Fields": {"Overview,PremiereDate,MediaSourceCount"}, "EnableImageTypes": {"Primary,Thumb"}, "ImageTypeLimit": {"1"}})
	if seasonID != "" {
		q.Set("SeasonId", seasonID)
	}
	return &out, c.do(ctx, http.MethodGet, "/Shows/"+url.PathEscape(seriesID)+"/Episodes", q, nil, &out)
}

// Similar lists items like this one.
func (c *Client) Similar(ctx context.Context, id string, limit int) (*Items, error) {
	var out Items
	q := c.withUser(url.Values{"Limit": {fmt.Sprint(limit)}, "Fields": {ListFields}})
	return &out, c.do(ctx, http.MethodGet, "/Items/"+url.PathEscape(id)+"/Similar", q, nil, &out)
}

// Genres lists genres (of one kind of item).
func (c *Client) Genres(ctx context.Context, types string) (*Items, error) {
	var out Items
	q := c.withUser(url.Values{"SortBy": {"SortName"}, "Recursive": {"true"}})
	if types != "" {
		q.Set("IncludeItemTypes", types)
	}
	return &out, c.do(ctx, http.MethodGet, "/Genres", q, nil, &out)
}

// SetPlayed marks an item (a show or season: every episode) watched or not.
func (c *Client) SetPlayed(ctx context.Context, id string, played bool) error {
	m := http.MethodPost
	if !played {
		m = http.MethodDelete
	}
	return c.do(ctx, m, "/UserPlayedItems/"+url.PathEscape(id), c.withUser(nil), nil, nil)
}

// SetFavorite stars an item or takes the star away.
func (c *Client) SetFavorite(ctx context.Context, id string, fav bool) error {
	m := http.MethodPost
	if !fav {
		m = http.MethodDelete
	}
	return c.do(ctx, m, "/UserFavoriteItems/"+url.PathEscape(id), c.withUser(nil), nil, nil)
}

// SaveUserData writes a person's state for an item (resume point, played).
func (c *Client) SaveUserData(ctx context.Context, id string, data map[string]any) error {
	return c.do(ctx, http.MethodPost, "/UserItems/"+url.PathEscape(id)+"/UserData", c.withUser(nil), data, nil)
}

// Counts is /Items/Counts.
type Counts struct {
	MovieCount      int `json:"MovieCount"`
	SeriesCount     int `json:"SeriesCount"`
	EpisodeCount    int `json:"EpisodeCount"`
	ArtistCount     int `json:"ArtistCount"`
	ProgramCount    int `json:"ProgramCount"`
	TrailerCount    int `json:"TrailerCount"`
	SongCount       int `json:"SongCount"`
	AlbumCount      int `json:"AlbumCount"`
	MusicVideoCount int `json:"MusicVideoCount"`
	BoxSetCount     int `json:"BoxSetCount"`
	BookCount       int `json:"BookCount"`
	ItemCount       int `json:"ItemCount"`
}

// Counts reads how many films, shows and episodes the person can see.
func (c *Client) Counts(ctx context.Context) (*Counts, error) {
	var out Counts
	return &out, c.do(ctx, http.MethodGet, "/Items/Counts", c.withUser(nil), nil, &out)
}

// ---- playback ----

// PlaybackInfo is the server's answer about how to play an item.
type PlaybackInfo struct {
	MediaSources  []MediaSource `json:"MediaSources"`
	PlaySessionID string        `json:"PlaySessionId,omitempty"`
	ErrorCode     string        `json:"ErrorCode,omitempty"`
}

// PlaybackInfo asks how an item can be played on a device with this profile.
func (c *Client) PlaybackInfo(ctx context.Context, id string, body map[string]any) (*PlaybackInfo, error) {
	var out PlaybackInfo
	body["UserId"] = c.UserID
	if err := c.do(ctx, http.MethodPost, "/Items/"+url.PathEscape(id)+"/PlaybackInfo", c.withUser(nil), body, &out); err != nil {
		return nil, err
	}
	if out.ErrorCode != "" {
		return nil, fmt.Errorf("Jellyfin can't play this here: %s", out.ErrorCode)
	}
	return &out, nil
}

// Report tells Jellyfin playback started, progressed or stopped
// (kind "", "Progress" or "Stopped"), so resume points and "now playing"
// stay right in every other Jellyfin app.
func (c *Client) Report(ctx context.Context, kind string, body map[string]any) error {
	p := "/Sessions/Playing"
	if kind != "" {
		p += "/" + kind
	}
	return c.do(ctx, http.MethodPost, p, nil, body, nil)
}

// StopEncoding ends the transcode of a play session.
func (c *Client) StopEncoding(ctx context.Context, playSessionID string) error {
	return c.do(ctx, http.MethodDelete, "/Videos/ActiveEncodings", url.Values{"deviceId": {c.DeviceID}, "playSessionId": {playSessionID}}, nil, nil)
}

// Segment is an intro, recap, credits… mark (Jellyfin 10.10+, from a plugin such as Intro Skipper).
type Segment struct {
	ID         string `json:"Id"`
	ItemID     string `json:"ItemId"`
	Type       string `json:"Type"` // Intro | Outro | Recap | Preview | Commercial | Unknown
	StartTicks int64  `json:"StartTicks"`
	EndTicks   int64  `json:"EndTicks"`
}

// Segments reads an item's media segments (none on older servers).
func (c *Client) Segments(ctx context.Context, id string) ([]Segment, error) {
	var out struct {
		Items []Segment `json:"Items"`
	}
	err := c.do(ctx, http.MethodGet, "/MediaSegments/"+url.PathEscape(id), nil, nil, &out)
	return out.Items, err
}

// Raw sends a request as the person and returns the answer unread (streams,
// HLS playlists and segments, subtitles, images).
func (c *Client) Raw(ctx context.Context, method, path, rawQuery string, hdr http.Header) (*http.Response, error) {
	return c.RawBody(ctx, method, path, rawQuery, hdr, nil)
}

// RawBody is Raw with a request body (the /jellyfin gateway's POSTs).
func (c *Client) RawBody(ctx context.Context, method, path, rawQuery string, hdr http.Header, body io.Reader) (*http.Response, error) {
	u := c.Base + path
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	r, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	for k, vs := range hdr {
		for _, v := range vs {
			r.Header.Add(k, v)
		}
	}
	r.Header.Set("Authorization", c.Authorization())
	return streamClient.Do(r)
}

// streamClient has no overall timeout: a film streams for hours.
var streamClient = &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConnsPerHost: 32, ResponseHeaderTimeout: 60 * time.Second, IdleConnTimeout: 90 * time.Second}}
