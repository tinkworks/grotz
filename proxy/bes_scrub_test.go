package main

import (
	"encoding/base64"
	"strings"
	"testing"
)

// A machine's key is 64 hex digits, a tenant's too.
const ownKey = "3f9a1c0b7d5e2846a0b1c2d3e4f5061728394a5b6c7d8e9f00112233445566aa"

// None of the characters that hold the key alone may stay, whatever is around it.
func TestOwnKeyInBase64AfterAnyNumberOfBytes(t *testing.T) {
	scrub := newScrubber([]string{ownKey})
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding} {
		for before := range 7 {
			for _, after := range []string{"", "\n", "\r\n", ":x", " and more"} {
				secret := strings.Repeat("u", before) + ownKey + after
				got := scrub.line("output: " + encoding.EncodeToString([]byte(secret)) + " end")
				rest := strings.Replace(got, removed, "", 1)
				if !strings.HasPrefix(got, "output: ") || !strings.HasSuffix(got, " end") || rest == got {
					t.Fatalf("%d bytes before, %q after: %q", before, after, got)
				}
				// What may stay: the bytes around the key, and the character at each of its ends that they share.
				if most := len("output:  end") + (before+len(after)+2)*4/3 + 6; len(rest) > most {
					t.Fatalf("%d bytes before, %q after: %q has more than %d characters", before, after, got, most)
				}
			}
		}
	}
}

// base64 without -w0 begins a new line after 76 characters, and lines are scrubbed one by one.
func TestOwnKeyInWrappedBase64(t *testing.T) {
	scrub := newScrubber([]string{ownKey})
	for before := range 76 {
		text := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("u", before) + ownKey))
		whole := ""
		for len(text) > 0 {
			n := min(76, len(text))
			whole += scrub.line(text[:n])
			text = text[n:]
		}
		for i := 0; i+partSize <= len(whole); i++ {
			if _, known := scrub.parts[whole[i:i+partSize]]; known {
				t.Fatalf("%d bytes before: %q", before, whole)
			}
		}
		if !strings.Contains(whole, removed) {
			t.Fatalf("%d bytes before: %q", before, whole)
		}
	}
}

func TestPartsOfOwnKey(t *testing.T) {
	scrub := newScrubber([]string{ownKey})
	for line, want := range map[string]string{
		"a " + ownKey + " b " + ownKey:             "a " + removed + " b " + removed,
		ownKey[:20] + "|" + ownKey[30:]:            removed + "|" + removed,
		ownKey[5 : 5+partSize]:                     removed,
		ownKey[:partSize-1]:                        ownKey[:partSize-1], // too short to tell
		ownKey[:20] + ownKey[:20]:                  removed + removed,
		"x" + ownKey[:20] + "y":                    "x" + removed + "y",
		strings.ToUpper(ownKey[10:40]):             removed,
		"nothing to see in this line of some size": "nothing to see in this line of some size",
		"": "",
	} {
		if got := scrub.line(line); got != want {
			t.Errorf("%q became %q, not %q", line, got, want)
		}
	}
	none := newScrubber(nil)
	if got := none.line(ownKey); got != ownKey {
		t.Errorf("without a secret: %q", got)
	}
}

// What stands beside the key in one value is as secret as before.
func TestASecretBesideOwnKeyGoesToo(t *testing.T) {
	scrub := newScrubber([]string{ownKey})
	for before := range 3 {
		value := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("u", before) + ownKey + ":hunter2-OTHER-password"))
		if got := scrub.line("token=" + value + " end"); got != "token="+removed+" end" {
			t.Errorf("%d bytes before: %q", before, got)
		}
	}
}

func BenchmarkScrubbingOwnKey(b *testing.B) {
	scrub := newScrubber([]string{ownKey, strings.ToUpper(ownKey[:32])})
	line := strings.Repeat("compiling //some/package:target in 3 steps; ", 300)
	b.SetBytes(int64(len(line)))
	for b.Loop() {
		scrub.removeParts(line)
	}
}
