package server

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"

	"golang.org/x/crypto/argon2"
)

// Password hashing: argon2id with OWASP's low-memory parameters. The
// container is capped at 128 MB (deploy/), so hashes also run one at a time.
const (
	argonMemory  = 19 * 1024 // KiB
	argonTime    = 2
	argonThreads = 1
	argonKeyLen  = 32
)

var argonMu sync.Mutex

func argonKey(pw string, salt []byte, t, m uint32, p uint8, n uint32) []byte {
	argonMu.Lock()
	defer argonMu.Unlock()
	return argon2.IDKey([]byte(pw), salt, t, m, p, n)
}

// hashPassword returns a PHC string, which records its parameters so they
// can be raised later.
func hashPassword(pw string) string {
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	k := argonKey(pw, salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	e := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		e.EncodeToString(salt), e.EncodeToString(k))
}

// decoyHash is checked for usernames that don't exist, so they take as long.
var decoyHash = sync.OnceValue(func() string { return hashPassword(randomToken(16)) })

// verifyPassword checks pw against a PHC string. Anything that isn't one
// (” and '!') matches nothing.
func verifyPassword(phc, pw string) bool {
	f := strings.Split(phc, "$")
	if len(f) != 6 || f[1] != "argon2id" {
		return false
	}
	var v int
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(f[2], "v=%d", &v); err != nil || v != argon2.Version {
		return false
	}
	if _, err := fmt.Sscanf(f[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil || t == 0 || p == 0 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(f[4])
	want, err2 := base64.RawStdEncoding.DecodeString(f[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare(argonKey(pw, salt, t, m, p, uint32(len(want))), want) == 1
}

const (
	minPassword      = 12
	minAdminPassword = 16
	maxPassword      = 1024
)

// common-passwords.txt: the entries of at least 12 characters in the UK
// NCSC's list of the 100,000 most used passwords, lower case.
//
//go:embed common-passwords.txt
var commonPasswordsTxt string

var commonPasswords = sync.OnceValue(func() map[string]bool {
	m := map[string]bool{}
	for _, l := range strings.Fields(commonPasswordsTxt) {
		m[l] = true
	}
	return m
})

// passwordProblem says why u can't use pw, or "".
func passwordProblem(u *User, pw string) string {
	least := minPassword
	if u.Admin() {
		least = minAdminPassword
	}
	low := strings.ToLower(pw)
	switch {
	case len([]rune(pw)) < least:
		return fmt.Sprintf("Use at least %d characters. A few unrelated words work well.", least)
	case len(pw) > maxPassword:
		return "That password is too long."
	case strings.Contains(low, strings.ToLower(u.Username)):
		return "The password can't contain your username."
	case commonPasswords()[low]:
		return "That is a commonly used password. Choose another."
	}
	return ""
}
