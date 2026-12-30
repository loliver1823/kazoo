package backend

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const communityDownloadPath = "/api/dl"

var communityURLSeedParts = [][]byte{
	[]byte("spotif"),
	[]byte("lac:co"),
	[]byte("mmunity:url:v1"),
}

var communityURLAAD = []byte("spotiflac|community|url|v1")

// The spotbye Qobuz (qbz-oss) and Amazon (amz-oss) hosts were retired
// upstream (every request 404s, measured 2026-11-03); those sources now go
// through the zarz backend (zarz_session.go). Only Tidal and the
// verification service remain here.
var (
	tidalCommunityURLNonce = []byte{
		0x67, 0xfc, 0xe8, 0xc2, 0x2e, 0x43, 0xef, 0x00, 0x03, 0x8e, 0xf7, 0x7c,
	}
	tidalCommunityURLCiphertext = []byte{
		0xeb, 0x2e, 0x2e, 0x26, 0xbf, 0x49, 0x8f, 0xc7, 0x5e, 0x14, 0x6c, 0xfb,
		0xd2, 0x24, 0x07, 0xf0, 0x9d, 0x17, 0x55, 0x03, 0x1b, 0x09, 0x20, 0x31,
		0x71, 0xeb, 0xf8, 0x7c, 0x33, 0x7d,
	}
	tidalCommunityURLTag = []byte{
		0xa8, 0x67, 0xc6, 0x71, 0x4c, 0x5c, 0x2a, 0xfc, 0x4e, 0x83, 0xfc, 0x0b,
		0x36, 0xcc, 0x21, 0xe9,
	}

	communityVerifyURLNonce = []byte{
		0x37, 0x68, 0x07, 0x7e, 0xe1, 0x02, 0x94, 0xd7, 0x24, 0xd7, 0xdc, 0x54,
	}
	communityVerifyURLCiphertext = []byte{
		0x01, 0x6d, 0xb0, 0x5f, 0x66, 0x08, 0xab, 0x6a, 0x99, 0x66, 0x5b, 0xfc,
		0x70, 0x99, 0xe6, 0xdb, 0x54, 0xa7, 0x9e, 0x20, 0xb9, 0x6b, 0xd3, 0xca,
		0x42, 0xb4, 0xaf, 0xc5, 0x69,
	}
	communityVerifyURLTag = []byte{
		0x1d, 0x91, 0x11, 0xce, 0xf7, 0xe2, 0x18, 0x76, 0xe0, 0x5d, 0xb3, 0xc5,
		0xee, 0x99, 0xe4, 0xf2,
	}
)

var (
	communityURLGCMOnce sync.Once
	communityURLGCM     cipher.AEAD
	communityURLGCMErr  error
)

func communityURLCipher() (cipher.AEAD, error) {
	communityURLGCMOnce.Do(func() {
		hasher := sha256.New()
		for _, part := range communityURLSeedParts {
			hasher.Write(part)
		}
		block, err := aes.NewCipher(hasher.Sum(nil))
		if err != nil {
			communityURLGCMErr = err
			return
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			communityURLGCMErr = err
			return
		}
		communityURLGCM = gcm
	})
	return communityURLGCM, communityURLGCMErr
}

func decryptCommunityURL(nonce, ciphertext, tag []byte) (string, error) {
	gcm, err := communityURLCipher()
	if err != nil {
		return "", err
	}
	sealed := make([]byte, 0, len(ciphertext)+len(tag))
	sealed = append(sealed, ciphertext...)
	sealed = append(sealed, tag...)
	plaintext, err := gcm.Open(nil, nonce, sealed, communityURLAAD)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

const communityRateLimitMaxRetries = 6

const communityRateLimitFallbackWait = 30 * time.Second

const communityCooldownFallbackMessage = "The server is taking a scheduled short break. Please try again in about %d minute(s)."

type communityCooldownError struct {
	service string
	seconds int
	message string
}

func (e *communityCooldownError) Error() string {
	return e.message
}

func IsCommunityCooldownError(err error) bool {
	_, ok := err.(*communityCooldownError)
	return ok
}

func GetTidalCommunityDownloadURL() string {
	base, _ := decryptCommunityURL(tidalCommunityURLNonce, tidalCommunityURLCiphertext, tidalCommunityURLTag)
	return base + communityDownloadPath
}

func GetCommunityVerifyURL() string {
	base, _ := decryptCommunityURL(communityVerifyURLNonce, communityVerifyURLCiphertext, communityVerifyURLTag)
	return base
}

func communityRetryAfter(resp *http.Response) time.Duration {
	if resp == nil {
		return communityRateLimitFallbackWait
	}
	if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs >= 0 {
			return time.Duration(secs)*time.Second + 250*time.Millisecond
		}
	}
	if reset := strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")); reset != "" {
		if epoch, err := strconv.ParseInt(reset, 10, 64); err == nil {
			if wait := time.Until(time.Unix(epoch, 0)); wait > 0 {
				return wait + 250*time.Millisecond
			}
		}
	}
	return communityRateLimitFallbackWait
}

func newCommunityCooldownError(service string, resp *http.Response) *communityCooldownError {
	seconds := 0
	message := ""
	if resp != nil {
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
				seconds = secs
			}
		}
		if body, err := io.ReadAll(io.LimitReader(resp.Body, 4096)); err == nil {
			var parsed struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(body, &parsed) == nil {
				message = strings.TrimSpace(parsed.Error)
			}
		}
		resp.Body.Close()
	}

	if seconds <= 0 {
		seconds = int(communityRateLimitFallbackWait / time.Second)
	}
	if message == "" {
		message = fmt.Sprintf(communityCooldownFallbackMessage, max(1, (seconds+59)/60))
	}

	SetServiceCooldown(service, float64(seconds), message)
	Dbgf("%s community API on scheduled cooldown (503), back in ~%ds\n", service, seconds)

	return &communityCooldownError{service: service, seconds: seconds, message: message}
}

func doCommunityRequest(client *http.Client, service string, reqFn func() (*http.Request, error)) (*http.Response, error) {
	var lastErr error
	verificationRetried := false
	// The server said when it will be back; asking earlier only repeats that.
	if left := ServiceCooldownRemaining(service); left > 0 {
		return nil, &communityCooldownError{service: service, seconds: int(left.Seconds()) + 1, message: serviceCooldownMessage(service)}
	}
	for attempt := 0; attempt <= communityRateLimitMaxRetries; attempt++ {
		// Wait out the learned meter first. Asking early only earns a 429
		// telling us to wait exactly this long anyway.
		if delay := communityPaceDelay(service); delay > 0 {
			Dbgf("%s pacing: next download in %.0fs\n", service, delay.Seconds())
			SetRateLimitCooldown(delay.Seconds())
			sleepErr := SleepWithDownloadContext(delay)
			ClearRateLimitCooldown()
			if sleepErr != nil {
				return nil, sleepErr
			}
		}

		req, err := reqFn()
		if err != nil {
			return nil, err
		}

		// Bound to the executing download: removing or cancelling its queue
		// row aborts the request in flight.
		resp, err := client.Do(req.WithContext(ActiveDownloadContext()))
		if err != nil {
			return nil, err
		}

		if resp.StatusCode == http.StatusServiceUnavailable {
			ClearRateLimitCooldown()
			return nil, newCommunityCooldownError(service, resp)
		}
		// Stale/revoked session: drop it and re-verify once, then retry.
		if (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusPreconditionRequired) && !verificationRetried {
			resp.Body.Close()
			Notef("community refused the pass for %s: status %d", service, resp.StatusCode)
			clearCommunitySessionCredentials()
			verificationRetried = true
			attempt--
			continue
		}

		if resp.StatusCode != http.StatusTooManyRequests &&
			resp.StatusCode != http.StatusBadGateway &&
			resp.StatusCode != http.StatusGatewayTimeout {
			ClearRateLimitCooldown()
			ClearServiceCooldown(service)
			noteCommunityAccepted(service)
			return resp, nil
		}

		var wait time.Duration
		if resp.StatusCode == http.StatusTooManyRequests {
			wait = communityRetryAfter(resp)
			noteCommunityRefused(service, wait)
			lastErr = fmt.Errorf("%s community API rate limited (429)", service)
		} else {
			wait = time.Duration(attempt+1) * 5 * time.Second
			lastErr = fmt.Errorf("%s community API returned %d", service, resp.StatusCode)
		}
		resp.Body.Close()

		if attempt == communityRateLimitMaxRetries {
			break
		}
		Dbgf("%s transient error, waiting %.0fs before retry (%d/%d)...\n", service, wait.Seconds(), attempt+1, communityRateLimitMaxRetries)
		SetRateLimitCooldown(wait.Seconds())
		if sleepErr := SleepWithDownloadContext(wait); sleepErr != nil {
			ClearRateLimitCooldown()
			return nil, sleepErr
		}
		ClearRateLimitCooldown()
	}
	return nil, lastErr
}
