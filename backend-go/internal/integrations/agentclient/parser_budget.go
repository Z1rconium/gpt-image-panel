package agentclient

import "fmt"

const (
	// MaxToolCallsPerRound matches the Agent runner's per-round tool-call limit.
	// The parser enforces it before retaining another streamed call or emitting
	// another non-streamed call.
	MaxToolCallsPerRound = 8

	// MaxToolCallArgumentsBytes bounds the raw JSON arguments retained for one
	// call. The default tool schema allows four 4000-character prompts per call;
	// 256 KiB also accommodates compact JSON where non-BMP runes use twelve-byte
	// surrogate-pair escapes, along with IDs and object syntax.
	MaxToolCallArgumentsBytes = 256 * 1024

	// MaxToolArgumentsBytesPerRound bounds the sum of raw argument bytes retained
	// across all calls in one model round. It is intentionally lower than the
	// call-count times the per-call limit so the aggregate budget is independent.
	// It still permits four maximum-size calls, or the three maximum-size image
	// batches allowed by the default twelve-images-per-turn tool budget.
	MaxToolArgumentsBytesPerRound = 1024 * 1024
)

func checkNewToolCall(existingCalls int) error {
	if existingCalls >= MaxToolCallsPerRound {
		return &ClientError{
			Status:  502,
			Message: fmt.Sprintf("Agent model requested too many tool calls in one round (limit %d)", MaxToolCallsPerRound),
		}
	}
	return nil
}

func toolCallArgumentsLimitError() error {
	return &ClientError{
		Status:  502,
		Message: fmt.Sprintf("Agent model tool call arguments exceed the per-call limit of %d bytes", MaxToolCallArgumentsBytes),
	}
}

func toolArgumentsTotalLimitError() error {
	return &ClientError{
		Status:  502,
		Message: fmt.Sprintf("Agent model tool call arguments exceed the per-round total limit of %d bytes", MaxToolArgumentsBytesPerRound),
	}
}

// toolArgumentBudget tracks retained raw argument bytes, not cumulative delta
// bytes. Responses streams may repeat a complete argument snapshot in added,
// done, and completed events; replacing a snapshot must not consume the round
// budget repeatedly. Every individual snapshot and delta is still checked
// against the per-call limit before it is retained.
type toolArgumentBudget struct {
	totalBytes int
}

// resizeArguments validates and records replacing oldBytes with newBytes.
// Callers must not mutate the corresponding argument buffer unless this returns
// nil. The subtraction also makes replacement of an existing call safe.
func (b *toolArgumentBudget) resizeArguments(oldBytes, newBytes int) error {
	if newBytes > MaxToolCallArgumentsBytes {
		return toolCallArgumentsLimitError()
	}
	if oldBytes < 0 || newBytes < 0 || oldBytes > b.totalBytes {
		return &ClientError{Status: 502, Message: "Agent model tool argument budget state is invalid"}
	}
	bytesWithoutCall := b.totalBytes - oldBytes
	if newBytes > MaxToolArgumentsBytesPerRound-bytesWithoutCall {
		return toolArgumentsTotalLimitError()
	}
	b.totalBytes = bytesWithoutCall + newBytes
	return nil
}

// appendArguments checks a streamed delta without overflowing the size
// calculation, then records the additional retained bytes.
func (b *toolArgumentBudget) appendArguments(currentBytes int, delta string) error {
	if currentBytes < 0 || currentBytes > MaxToolCallArgumentsBytes || len(delta) > MaxToolCallArgumentsBytes-currentBytes {
		return toolCallArgumentsLimitError()
	}
	return b.resizeArguments(currentBytes, currentBytes+len(delta))
}
