package auth_client

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"

	"github.com/pmurley/go-fantrax"
	"github.com/pmurley/go-fantrax/models"
	log "github.com/sirupsen/logrus"
)

const CacheDir string = "./.fantrax-cache"

type FantraxRequest struct {
	Msgs []FantraxMessage `json:"msgs"`
}

type FantraxMessage struct {
	Method string      `json:"method"`
	Data   interface{} `json:"data"`
}

type Client struct {
	http.Client
	LeagueID string
	UseCache bool
	UserInfo *models.UserInfo
}

// APIVersion is the client version sent in every /fxpa/req payload.
// Fantrax validates this server-side and returns STALE_CLIENT (empty responses)
// when it is outdated. Update here when Fantrax deploys a new version.
//
// Find the current value in the Fantrax web app's embedded package.json. It
// ships inside the top-level main bundle. The bundler writes the literal with
// backticks today and wrote it with double quotes before, so keep the quote
// character a wildcard:
//
//	curl -s https://www.fantrax.com/ | grep -oE 'src="main-[A-Za-z0-9]+\.js"'
//	curl -s https://www.fantrax.com/main-<HASH>.js | grep -ohE 'name:.fantrax.,version:.[0-9.]+.'
//
// Do not follow the chunk-<HASH>.js files. They held the version until Angular
// moved package.json into the main bundle. They hold no version now.
//
// Confirm before you ship. The gate is checked ahead of auth, so an
// unauthenticated probe separates the two cases cleanly:
//
//	curl -s -X POST https://www.fantrax.com/fxpa/req -H 'Content-Type: application/json' \
//	  --data-raw '{"msgs":[{"method":"getUserInfo","data":{}}],"uiv":3,"refUrl":"https://www.fantrax.com/","dt":0,"at":0,"av":"0.0","tz":"UTC","v":"<CANDIDATE>"}'
//
// A stale version returns pageError.code STALE_CLIENT. A current one returns
// WARNING_NOT_LOGGED_IN, which means the version passed.
//
// The gate is a floor, not an exact match. On 2026-12-03 the app served
// 189.0.1, and both 189.0.1 and 189.0.0 passed while 185.1.0 was rejected. Pin
// the value the app serves, because that is the value a browser sends.
const APIVersion = "189.0.1"

// BuildFullRequest wraps a msgs slice in the standard Fantrax /fxpa/req envelope.
// All calls to /fxpa/req must use this wrapper — omitting "v" or using a stale
// value triggers STALE_CLIENT responses with an empty responses array.
func BuildFullRequest(msgs []FantraxMessage, refUrl string) map[string]interface{} {
	return map[string]interface{}{
		"msgs":   msgs,
		"uiv":    3,
		"refUrl": refUrl,
		"dt":     0,
		"at":     0,
		"av":     "0.0",
		"tz":     "UTC",
		"v":      APIVersion,
	}
}

// fantraxPageError is the embedded error block Fantrax returns in the JSON body
// when a request fails (e.g. STALE_CLIENT when the API version is outdated).
// Fantrax always returns HTTP 200; callers must check the body, not the status.
type fantraxPageError struct {
	Code  string `json:"code"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// ReadBody reads resp.Body and checks for an embedded Fantrax pageError before
// returning the bytes. Any method calling /fxpa/req should use this instead of
// io.ReadAll so API errors surface immediately with a descriptive message rather
// than as a confusing downstream unmarshal or "no responses" failure.
//
// It returns an error for ANY non-empty pageError code, including benign ones
// like WARNING_NOT_LOGGED_IN. A caller that needs to branch on the code itself
// must unmarshal the body directly rather than calling this.
func ReadBody(resp *http.Response) ([]byte, error) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		PageError *fantraxPageError `json:"pageError"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil {
		if pe := envelope.PageError; pe != nil && pe.Code != "" {
			return nil, fmt.Errorf("fantrax API error %s: %s", pe.Code, pe.Text)
		}
	}
	return body, nil
}

// NewClient creates a new instance of the auth_client and fetches user info
func NewClient(leagueId string, useCache bool) (*Client, error) {
	client := &Client{
		Client:   http.Client{},
		LeagueID: leagueId,
		UseCache: useCache,
	}

	// Fetch user info including timezone data
	err := client.Login()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch user info during client initialization: %w", err)
	}

	return client, nil
}

// Do sends an HTTP request and returns an HTTP response
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	var cacheKey string
	var newBody io.ReadCloser
	var err error
	if c.UseCache {
		cacheKey, newBody, err = hashReadCloser(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = newBody
		log.Info("cache key: ", cacheKey)

		info, err := os.Stat(path.Join(CacheDir, cacheKey))

		if err == nil && info.Size() > 0 {
			cachedResponse, err := os.Open(path.Join(CacheDir, cacheKey))
			if err != nil {
				return nil, err
			}

			// Read the file content
			cachedData, err := io.ReadAll(cachedResponse)
			if err != nil {
				cachedResponse.Close()
				return nil, err
			}
			cachedResponse.Close()

			// Create a new reader from the data
			response := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBuffer(cachedData)),
			}
			log.Info("cache hit")
			return response, nil
		}
		log.Info("cache miss")
	}

	cookiesString, err := GetCookies()
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", cookiesString)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, err
	}

	if c.UseCache {
		// Read the entire response body
		respData, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to read response body: %w", err)
		}
		resp.Body.Close()

		// Write to cache file
		err = os.MkdirAll(CacheDir, 0755)
		if err != nil {
			return nil, fmt.Errorf("failed to create cache directory: %w", err)
		}

		err = os.WriteFile(path.Join(CacheDir, cacheKey), respData, 0644)
		if err != nil {
			return nil, fmt.Errorf("failed to write cache file: %w", err)
		}

		// Create a new response body for the consumer
		resp.Body = io.NopCloser(bytes.NewBuffer(respData))
	}

	return resp, nil
}

func hashReadCloser(rc io.ReadCloser) (string, io.ReadCloser, error) {
	// Read all bytes from the reader
	body, err := io.ReadAll(rc)
	if err != nil {
		return "", nil, fmt.Errorf("failed to read content: %w", err)
	}

	// Create a new reader with the same content for the caller
	newReader := io.NopCloser(bytes.NewBuffer(body))

	// Calculate MD5 hash
	hash := md5.Sum(body)
	hashStr := hex.EncodeToString(hash[:])

	return hashStr, newReader, nil
}

// LoginResponse represents the structure of the login API response
type LoginResponse struct {
	Responses []struct {
		Data struct {
			UserInfo models.UserInfo `json:"userInfo"`
		} `json:"data"`
	} `json:"responses"`
}

// Login calls the login endpoint and stores user info including timezone data
func (c *Client) Login() error {
	fullRequest := BuildFullRequest(
		[]FantraxMessage{{Method: "login", Data: map[string]interface{}{}}},
		fmt.Sprintf("https://www.fantrax.com/newui/fantasy/miscellaneous.go?leagueId=%s", c.LeagueID),
	)

	jsonStr, err := json.Marshal(fullRequest)
	if err != nil {
		return fmt.Errorf("failed to marshal login request: %w", err)
	}

	req, err := http.NewRequest("POST", "https://www.fantrax.com/fxpa/req?leagueId="+c.LeagueID, bytes.NewBuffer(jsonStr))
	if err != nil {
		return fmt.Errorf("failed to create login request: %w", err)
	}

	resp, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send login request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login API returned non-200 status code: %d", resp.StatusCode)
	}

	body, err := ReadBody(resp)
	if err != nil {
		return fmt.Errorf("failed to read login response body: %w", err)
	}

	var loginResponse LoginResponse
	err = json.Unmarshal(body, &loginResponse)
	if err != nil {
		return fmt.Errorf("failed to unmarshal login response: %w", err)
	}

	if len(loginResponse.Responses) == 0 {
		return fmt.Errorf("no responses in login response")
	}

	// Store the user info in the client
	c.UserInfo = &loginResponse.Responses[0].Data.UserInfo

	// Verify authentication succeeded by checking for user data
	// When auth fails, Fantrax returns HTTP 200 but with no userInfo data
	if c.UserInfo.UserID == "" {
		return fmt.Errorf("authentication failed: invalid or expired credentials")
	}

	return nil
}

// GetCurrentPeriod fetches the current scoring period from Fantrax
// This uses the public API to get the current period number
func (c *Client) GetCurrentPeriod() (int, error) {
	// Use the public fantrax client to get rosters which includes the current period
	publicClient, err := fantrax.NewClient(c.LeagueID, false)
	if err != nil {
		return 0, fmt.Errorf("failed to create public client: %w", err)
	}

	rosters, err := publicClient.GetTeamRosters()
	if err != nil {
		return 0, fmt.Errorf("failed to get team rosters: %w", err)
	}

	return rosters.Period, nil
}
