package mailparse

import "regexp"

var (
	// The address behind a link, as writeLinkTargetAfterLinkText writes it. The
	// address itself may hold brackets. Go's \s is ASCII only, and mail often
	// holds a no-break space after an address.
	linkTargetAfterLinkTextPattern = regexp.MustCompile(`\s*\(https?://[^\s\p{Z}()]*(?:\([^\s\p{Z}()]*\)[^\s\p{Z}()]*)*\s*\)([.,;:!?]?)`)
	// The first hundred characters of an address name the site and the page. In
	// the addresses bulk mail prints, a thousand random letters can follow.
	webAddressAfterFirstHundredCharactersPattern = regexp.MustCompile(`(https?://[^\s\p{Z}<>()"]{92})[^\s\p{Z}<>()"]+`)
)

// EmailSearchText is a body as its reader takes it in: without the address
// behind each link, and with the start of an address too long to read. The
// random letters in such addresses match words nobody wrote.
func EmailSearchText(emailBodyText string) string {
	withoutLinkTargets := linkTargetAfterLinkTextPattern.ReplaceAllString(emailBodyText, "$1 ")
	return webAddressAfterFirstHundredCharactersPattern.ReplaceAllString(withoutLinkTargets, "$1…")
}
