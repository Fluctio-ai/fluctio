package agent

// Request-scoped media budgeting, ported in shape from MiniMax Code's
// request-media layer (github.com/MiniMax-AI/minimax-code, MIT): an
// image-heavy request can exceed the provider's payload limit before the
// model even sees it, surfacing as an HTTP 413 / "request_too_large" that
// text compaction cannot fix. Two guards:
//
//   - applyMediaBudget runs before every main-loop LLM call: data-URL images
//     are re-encoded smaller (then replaced by a placeholder) until the
//     request fits the budget. Request-scoped by design — the canonical
//     session history keeps its original images, and the next turn re-applies
//     the same budget.
//   - dropMediaToWatermark is the 413 recovery path: shed the oldest images
//     outright until the estimate is under half the budget, and retry once.

import (
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/fluctio-ai/fluctio/internal/agent/tools"
	"github.com/fluctio-ai/fluctio/internal/provider"
)

// mediaRequestBudgetBytes caps the total data-URL payload an outgoing
// request may carry. 16MB sits under every supported provider's request
// limit (OpenAI's hard cap is ~20MB of images per request) while leaving
// room for the text around them. A var so tests can shrink it.
var mediaRequestBudgetBytes = 16 * 1024 * 1024

// mediaShrinkLadder is the descending longest-side ladder the budget applies
// per message: the oldest image-bearing message shrinks one step per shed
// round, and once the ladder is exhausted its images become placeholders.
var mediaShrinkLadder = []int{1024, 768, 512, 384}

// mediaPlaceholder replaces a shed image in the request. One placeholder per
// message, no matter how many images it carried.
const mediaPlaceholder = "[image omitted from this request: media payload budget exceeded]"

// mediaTooLargePatterns are the lowercased body fragments providers use for
// a request-payload rejection (including 400s that mean "too big" rather
// than "too long"). Shared by loop.go's classifyLLMError and
// isMediaTooLargeError so the two routings cannot drift apart.
var mediaTooLargePatterns = []string{
	"request_too_large",
	"payload too large",
	"request too large",
	"request entity too large",
	"entity too large",
}

// hasMediaTooLargePhrase reports whether the lowercased error text names a
// request-payload rejection.
func hasMediaTooLargePhrase(lower string) bool {
	for _, pat := range mediaTooLargePatterns {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

// estimateMediaBytes sums the data-URL payloads an image-bearing request
// would ship. http(s) references are pointers, not payloads, so they cost
// nothing at the transport layer.
func estimateMediaBytes(messages []provider.Message) int {
	total := 0
	for i := range messages {
		total += estimateMessageMediaBytes(messages[i])
	}
	return total
}

// estimateMessageMediaBytes sums one message's inline data-URL payloads.
func estimateMessageMediaBytes(m provider.Message) int {
	total := 0
	for _, part := range m.ContentParts {
		if isDataURLImage(part) {
			total += len(part.ImageURL.URL)
		}
	}
	return total
}

// isDataURLImage reports whether part is an inline (data:) image — the only
// image kind that carries transport payload.
func isDataURLImage(part provider.ContentPart) bool {
	return part.ImageURL != nil && strings.HasPrefix(part.ImageURL.URL, "data:")
}

// applyMediaBudget returns a request-scoped copy of messages whose image
// payloads fit mediaRequestBudgetBytes: the oldest image-bearing message
// shrinks one ladder step per round (bottom of the ladder → placeholders)
// until the estimate fits or no images remain. The caller's messages are
// never mutated — only copies of the messages that actually changed are
// written back.
func applyMediaBudget(messages []provider.Message) []provider.Message {
	total := estimateMediaBytes(messages)
	if total <= mediaRequestBudgetBytes {
		return messages
	}
	out := make([]provider.Message, len(messages))
	copy(out, messages)
	steps := make([]int, len(messages)) // ladder step per message

	for total > mediaRequestBudgetBytes {
		progressed := false
		for i := range out {
			if !hasDataURLImages(out[i]) {
				continue
			}
			before := estimateMessageMediaBytes(out[i])
			if steps[i] < len(mediaShrinkLadder) {
				shrunk := shrinkMessageImages(out[i], mediaShrinkLadder[steps[i]])
				if after := estimateMessageMediaBytes(shrunk); after < before {
					out[i] = shrunk
					total -= before - after
				}
				steps[i]++
			} else {
				out[i] = replaceImagesWithPlaceholder(out[i])
				total -= before
			}
			progressed = true
			break // one message per round: shed oldest first
		}
		if !progressed {
			break // no images left anywhere; the oversize is text-caused
		}
	}
	if total > mediaRequestBudgetBytes {
		slog.Warn("media budget still exceeded after shedding all images",
			"estimate", total, "budget", mediaRequestBudgetBytes)
	}
	return out
}

// hasDataURLImages reports whether the message carries inline (data:)
// image parts — the only images with transport payload. An http(s) image
// reference costs nothing to ship, so budget shedding must never target a
// message that carries only those.
func hasDataURLImages(m provider.Message) bool {
	for _, part := range m.ContentParts {
		if isDataURLImage(part) {
			return true
		}
	}
	return false
}

// shrinkMessageImages returns a copy of m with every data-URL image
// re-encoded at the given longest-side cap. Remote/http images (zero
// payload) and data URLs that fail to re-encode are left unchanged (the
// ladder will replace the data: ones with placeholders in later rounds).
func shrinkMessageImages(m provider.Message, maxSide int) provider.Message {
	parts := make([]provider.ContentPart, len(m.ContentParts))
	changed := false
	for i, part := range m.ContentParts {
		if !isDataURLImage(part) {
			parts[i] = part
			continue
		}
		if shrunk, ok := shrinkDataURL(part.ImageURL.URL, maxSide); ok {
			newPart := part
			newPart.ImageURL = &provider.ImageURL{URL: shrunk, Detail: part.ImageURL.Detail}
			parts[i] = newPart
			changed = true
			continue
		}
		parts[i] = part
	}
	if !changed {
		return m
	}
	out := m
	out.ContentParts = parts
	return out
}

// shrinkDataURL re-encodes a data:image/...;base64,... URL at the given
// longest-side cap, returning the new data URL.
func shrinkDataURL(url string, maxSide int) (string, bool) {
	const prefix = "base64,"
	idx := strings.Index(url, prefix)
	if idx < 0 {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(url[idx+len(prefix):])
	if err != nil {
		return "", false
	}
	encoded, err := tools.ReencodeImageData(raw, maxSide, 75)
	if err != nil {
		return "", false
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(encoded), true
}

// replaceImagesWithPlaceholder returns a copy of m with every data-URL
// image part swapped for a short text part; http(s) image references (zero
// payload) and text parts are preserved. One placeholder per message, no
// matter how many inline images it carried.
func replaceImagesWithPlaceholder(m provider.Message) provider.Message {
	var parts []provider.ContentPart
	mergedPlaceholder := false
	for _, part := range m.ContentParts {
		if isDataURLImage(part) {
			if mergedPlaceholder {
				continue
			}
			mergedPlaceholder = true
			parts = append(parts, provider.ContentPart{
				Type: "text",
				Text: mediaPlaceholder,
			})
			continue
		}
		parts = append(parts, part)
	}
	if !mergedPlaceholder {
		return m
	}
	out := m
	out.ContentParts = parts
	return out
}

// dropMediaToWatermark is the 413 recovery shed: replace the oldest images
// with placeholders until the estimate is under half the budget. The oldest
// image is shed FIRST regardless of the estimate — the provider rejected the
// actual payload, so shedding must happen even when the payload is under our
// own budget (the provider's limit is smaller than ours). Returns the new
// message slice and whether anything changed (false = nothing to shed; the
// caller falls back to text compaction).
func dropMediaToWatermark(messages []provider.Message) ([]provider.Message, bool) {
	out := make([]provider.Message, len(messages))
	copy(out, messages)
	changed := false
	if i, ok := oldestImageMessage(out); ok {
		out[i] = replaceImagesWithPlaceholder(out[i])
		changed = true
	}
	for estimateMediaBytes(out) > mediaRequestBudgetBytes/2 {
		shed := false
		for i := range out {
			if hasDataURLImages(out[i]) {
				out[i] = replaceImagesWithPlaceholder(out[i])
				changed = true
				shed = true
				break
			}
		}
		if !shed {
			break // no images left; the oversize is not media-caused
		}
	}
	return out, changed
}

// oldestImageMessage finds the first (oldest) message carrying image parts.
func oldestImageMessage(messages []provider.Message) (int, bool) {
	for i := range messages {
		if hasDataURLImages(messages[i]) {
			return i, true
		}
	}
	return 0, false
}

// isMediaTooLargeError reports whether an LLM call failure is a request-
// payload rejection (HTTP 413, or a body saying the request/payload is too
// large) rather than a prompt-context overflow. It only selects the recovery
// branch inside callLLMWithPTLRecovery's ErrContextTooLong path: the 413
// recovery sheds the oldest images first and retries once, and when there
// are no images to shed it falls straight through to text compaction.
func isMediaTooLargeError(err error) bool {
	var he *provider.HTTPError
	if errors.As(err, &he) && he.StatusCode == http.StatusRequestEntityTooLarge {
		return true
	}
	return hasMediaTooLargePhrase(strings.ToLower(err.Error()))
}
