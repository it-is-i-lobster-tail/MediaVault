package auth

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DeviceParams are the device details every sign-in request carries.
type DeviceParams struct {
	Name       string
	Platform   string // ios | ipados | macos | tvos | cli | other
	AppVersion string
	// DeviceID is the client's existing device id, if any. It is reused
	// (and its session replaced) only if it belongs to the user who signs
	// in; otherwise a new device is created.
	DeviceID string
}

// clean trims the name and checks every field. Every sign-in route calls
// it, so device text that reaches an approver's screen or a device list is
// plain text (see plainText).
func (d *DeviceParams) clean() error {
	d.Name = strings.TrimSpace(d.Name)
	if d.Name == "" || len(d.Name) > 128 {
		return fmt.Errorf("%w: device name must be 1-128 bytes", ErrInvalid)
	}
	if !plainText(d.Name) {
		return fmt.Errorf("%w: device name holds a control or format character, or is not UTF-8", ErrInvalid)
	}
	if !platforms[d.Platform] {
		return fmt.Errorf("%w: unknown device platform", ErrInvalid)
	}
	if len(d.AppVersion) > 64 || len(d.DeviceID) > 64 {
		return fmt.Errorf("%w: app version or device id too long", ErrInvalid)
	}
	if !plainText(d.AppVersion) || !plainText(d.DeviceID) {
		return fmt.Errorf("%w: app version or device id holds a control or format character, or is not UTF-8", ErrInvalid)
	}
	return nil
}

// notPlain reports a rune that may not appear in text people are shown:
// control characters (Cc: C0, DEL, C1 such as NEL), format characters (Cf:
// bidi overrides and isolates, zero-width spaces, the BOM, soft hyphen)
// and the line and paragraph separators (Zl, Zp). Any of them can reorder,
// hide or break a line in a list, a terminal or a log. The zero-width
// non-joiner and joiner (U+200C, U+200D) are allowed: Persian and Indic
// names need them, and so do emoji sequences.
func notPlain(r rune) bool {
	if r == '\u200c' || r == '\u200d' {
		return false
	}
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
}

// plainText reports whether s is valid UTF-8 without a notPlain rune.
func plainText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, notPlain)
}

// stripText drops invalid UTF-8 and notPlain runes, for text MediaVault
// takes from elsewhere (an issuer's name claim) rather than refusing it.
func stripText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || notPlain(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}
