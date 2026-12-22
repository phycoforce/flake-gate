package probe

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"path"
	"slices"
	"strings"
)

// narinfo is what a cache says about one store path.
type narinfo struct {
	storePath, narHash, narSize string
	references                  []string
	sigs                        []string // "<key name>:<base64>"
	ca                          bool     // content-addressed: valid without a signature
}

func parseNarinfo(body string) narinfo {
	var n narinfo
	for line := range strings.Lines(body) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), ":")
		value = strings.TrimSpace(value)
		switch key {
		case "StorePath":
			n.storePath = value
		case "NarHash":
			n.narHash = value
		case "NarSize":
			n.narSize = value
		case "References":
			n.references = strings.Fields(value)
		case "Sig":
			n.sigs = append(n.sigs, value)
		case "CA":
			n.ca = value != ""
		}
	}
	return n
}

// signedBy reports whether one of keys ("<name>:<base64>", as in
// trusted-public-keys) made one of the signatures. The name alone proves
// nothing: a cache that changes its key may keep the name.
func (n narinfo) signedBy(keys []string) bool {
	refs := make([]string, len(n.references))
	for i, r := range n.references {
		refs[i] = path.Dir(n.storePath) + "/" + path.Base(r)
	}
	slices.Sort(refs) // nix signs a sorted set
	refs = slices.Compact(refs)
	hash, ok := nix32Hash(n.narHash)
	if !ok {
		return false
	}
	message := []byte("1;" + n.storePath + ";" + hash + ";" + n.narSize + ";" + strings.Join(refs, ","))
	for _, sig := range n.sigs {
		name, s, _ := strings.Cut(sig, ":")
		signature, err := unpad64(s)
		if err != nil {
			continue
		}
		for _, k := range keys {
			kname, kdata, _ := strings.Cut(k, ":")
			key, err := unpad64(kdata)
			if err == nil && kname == name && len(key) == ed25519.PublicKeySize && ed25519.Verify(key, message, signature) {
				return true
			}
		}
	}
	return false
}

// unpad64 decodes base64 with or without the "=" at the end, as nix does.
func unpad64(s string) ([]byte, error) {
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
}

// signers names the keys that signed, for a message.
func (n narinfo) signers() string {
	var names []string
	for _, s := range n.sigs {
		name, _, _ := strings.Cut(s, ":")
		names = append(names, name)
	}
	if len(names) == 0 {
		return "nobody"
	}
	return strings.Join(names, ", ")
}

const nix32Alphabet = "0123456789abcdfghijklmnpqrsvwxyz"

// nix32Hash rewrites a sha256 hash the way nix signs it. Caches write hex,
// base64 and nix's own base 32.
func nix32Hash(hash string) (string, bool) {
	algo, digest, ok := strings.Cut(hash, ":")
	if !ok {
		algo, digest, _ = strings.Cut(hash, "-")
	}
	if algo != "sha256" {
		return "", false
	}
	if len(digest) == 52 {
		return "sha256:" + digest, true
	}
	raw, err := hex.DecodeString(digest)
	if err != nil {
		raw, err = base64.StdEncoding.DecodeString(digest)
	}
	if err != nil || len(raw) != 32 {
		return "", false
	}
	out := make([]byte, 0, 52)
	for n := 51; n >= 0; n-- {
		bit := n * 5
		i, j := bit/8, bit%8
		c := raw[i] >> j
		if i+1 < len(raw) {
			c |= raw[i+1] << (8 - j)
		}
		out = append(out, nix32Alphabet[c&0x1f])
	}
	return "sha256:" + string(out), true
}
