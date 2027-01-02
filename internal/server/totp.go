package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"html/template"
	"net/url"
	"strings"
	"time"

	"rsc.io/qr"
)

// Time-based one-time passwords (RFC 6238), as every authenticator app
// supports them: HMAC-SHA1, 6 digits, a new one every 30 seconds.

const (
	totpPeriod = 30
	totpDigits = 6
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// newTOTPSecret is 160 random bits, in the base32 that apps take.
func newTOTPSecret() string {
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return b32.EncodeToString(b)
}

func totpStep(t time.Time) int64 { return t.Unix() / totpPeriod }

func totpCode(secret string, step int64) string {
	key, err := b32.DecodeString(secret)
	if err != nil {
		return ""
	}
	m := hmac.New(sha1.New, key)
	_ = binary.Write(m, binary.BigEndian, step)
	sum := m.Sum(nil)
	n := binary.BigEndian.Uint32(sum[sum[len(sum)-1]&0xf:]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, n%1_000_000)
}

// matchTOTP returns the time step code is for, or 0. The step before and
// after count too: clocks differ, and typing takes time.
func matchTOTP(secret, code string, now time.Time) int64 {
	at, found := totpStep(now), int64(0)
	for step := at - 1; step <= at+1; step++ {
		if want := totpCode(secret, step); want != "" && subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			found = step
		}
	}
	return found
}

// totpURI is what the QR code says. host tells two servers apart in the app.
func totpURI(secret, username, host string) string {
	const issuer = "repo-tracker"
	return "otpauth://totp/" + url.PathEscape(issuer+":"+username+"@"+host) + "?" +
		url.Values{"secret": {secret}, "issuer": {issuer}}.Encode()
}

// qrImage is the text as a QR code in a data: URL.
func qrImage(text string) (template.URL, error) {
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		return "", err
	}
	return template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(c.PNG())), nil
}

// spaced splits a secret in groups of four, for typing it.
func spaced(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && i%4 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}
