// v3.221: links of shared article cards for the gateway's link reading.
//
// referenceURLs only sees the text of the current message. A member who
// quotes an article card, or shares one and then mentions the bot, has the
// link in the card, not in that text: the quote preview is cut at 160
// characters and the adjacent-card context lives in the prompt. With
// CW_V3221_CARD_URLS=1 (and CW_LLM_REFERENCE_URLS=1) the full link of that
// card is taken from its raw XML and named in "urls" after the links of the
// current message.
package cw

import (
	"fmt"
	"slices"
	"strings"

	"wxchatwarden/bot/internal/etree"
	"wxchatwarden/bot/internal/pyrt"
	"wxchatwarden/bot/internal/pystr"
	"wxchatwarden/bot/internal/store"
)

func v3221CardURLsEnabled() bool {
	return pyrt.StrSet("1", "true", "yes", "on")[strings.ToLower(pystr.Strip(pyrt.EnvStr("CW_V3221_CARD_URLS", "")))]
}

// cardURLsKey carries the card links in the per-reply config copy.
const cardURLsKey = "_v3221_card_urls"

// adjacentCardURLKey is set on the event when the sender's just-shared card
// was injected as adjacent context.
const adjacentCardURLKey = "_v3221_adjacent_card_url"

const cardXMLMaxChars = 200000

// quotedCardKey marks a config copy whose card link came from the quote.
const quotedCardKey = "_v3221_quoted_card"

// cardLinkURL is the http(s) link of a raw link card (appmsg type 5), or "".
// Like the store's card parser it accepts a <msg> or a bare <appmsg> root.
func cardLinkURL(raw string) string {
	upper := strings.ToUpper(raw)
	if pystr.Len(raw) > cardXMLMaxChars || strings.Contains(upper, "<!DOCTYPE") || strings.Contains(upper, "<!ENTITY") {
		return ""
	}
	start := strings.Index(raw, "<msg")
	if start < 0 {
		start = strings.Index(raw, "<appmsg")
	}
	if start < 0 {
		return ""
	}
	root, err := etree.FromString(raw[start:])
	if err != nil || root == nil {
		return ""
	}
	app := root
	if root.Tag != "appmsg" {
		app = root.Find(".//appmsg")
	}
	if app == nil || pystr.Strip(app.Text0("type")) != "5" {
		return ""
	}
	url := pystr.Strip(app.Text0("url"))
	if url == "" {
		url = pystr.Strip(app.Text0("lowurl"))
	}
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return ""
	}
	if urls := linkRe.FindAll(url); len(urls) != 1 || urls[0] != url || pystr.Len(url) > 2000 {
		return ""
	}
	return url
}

// v3221QuotedCardURL is the link of the article card the event quotes.
func v3221QuotedCardURL(ev *store.Event) string {
	qm := v37ParseQuotePayload(ev.RawContent)
	if qm == nil || qm.ReferType != 49 {
		return ""
	}
	return cardLinkURL(qm.Content)
}

// v3221WithCardURLs returns cfg with the card links of ev (quoted card
// first, then the adjacent shared card); cfg itself is never changed.
func v3221WithCardURLs(cfg pyrt.GroupCfg, ev *store.Event, scope string) pyrt.GroupCfg {
	if !v3221CardURLsEnabled() || !REFERENCE_URLS || ev == nil {
		return cfg
	}
	var urls, sources []string
	if url := v3221QuotedCardURL(ev); url != "" {
		urls, sources = append(urls, url), append(sources, "quote")
	}
	if url := ev.GetString(adjacentCardURLKey); url != "" && !slices.Contains(urls, url) {
		urls, sources = append(urls, url), append(sources, "adjacent")
	}
	if len(urls) == 0 {
		return cfg
	}
	out := pyrt.CopyMap(cfg)
	out[cardURLsKey] = urls
	if len(sources) > 0 && sources[0] == "quote" {
		out[quotedCardKey] = true
	}
	pyrt.Log(fmt.Sprintf("[v3.221-card-urls] %s local_id=%d sources=%s", scope, ev.LocalID, strings.Join(sources, ",")))
	return out
}

// v3221MergeCardURLs appends the card links in cfg to the links of the
// current message, up to LINK_LIMIT.
func v3221MergeCardURLs(urls []string, cfg pyrt.GroupCfg) []string {
	extra, _ := cfg[cardURLsKey].([]string)
	for _, url := range extra {
		if len(urls) >= LINK_LIMIT {
			break
		}
		if !slices.Contains(urls, url) {
			urls = append(urls, url)
		}
	}
	return urls
}

// v3221ReferenceURLs is referenceURLs(current) plus the card links in cfg.
// When the card link came from the quote, the rendered quote preview line of
// current (which may hold a cut-off copy of that link) is left out of the
// link search.
func v3221ReferenceURLs(current string, cfg pyrt.GroupCfg) []string {
	if quoted, _ := cfg[quotedCardKey].(bool); quoted {
		current = strings.SplitN(current, "\n  ↳ 回复", 2)[0]
	}
	return v3221MergeCardURLs(referenceURLs(current), cfg)
}

// v3221ResearchURLs is for the research prompt, which holds history and
// context as well as the question: a quoted card link goes first, then the
// prompt's links minus cut-off copies (prefixes) of a card link.
func v3221ResearchURLs(prompt string, cfg pyrt.GroupCfg) []string {
	extra, _ := cfg[cardURLsKey].([]string)
	if quoted, _ := cfg[quotedCardKey].(bool); !quoted || len(extra) == 0 {
		return v3221MergeCardURLs(referenceURLs(prompt), cfg)
	}
	urls := []string{extra[0]}
	for _, url := range referenceURLs(prompt) {
		plain := strings.ReplaceAll(url, "&amp;", "&")
		if !slices.ContainsFunc(extra, func(card string) bool { return strings.HasPrefix(card, plain) }) {
			urls = append(urls, url)
		}
	}
	return v3221MergeCardURLs(urls[:min(len(urls), LINK_LIMIT)], cfg)
}
