package application

import (
	"context"
	"iter"
	"maps"
)

const nativeOutputDiagnostic = "_gateway_native_output_diagnostic"

// NativeResponse projects a buffered response onto the native API and records
// only the signatures present in that response.
func NativeResponse(ctx context.Context, frame map[string]any) map[string]any {
	trace := traceFromContext(ctx)
	if finish := nativeFinishReason(frame); finish != "" && finish != "STOP" {
		frame = withoutUnconfirmedCalls(frame, trace)
	}
	RecordNativeStreamSignatures(ctx, frame)
	FinishNativeSignatureTrace(ctx)
	return frame
}

// NativeStreamFrames keeps the last Part for a successful official SDK
// terminal. A separate empty terminal causes the chat SDK to drop the turn.
func NativeStreamFrames(ctx context.Context, frames <-chan map[string]any, sdkTerminal bool) iter.Seq[map[string]any] {
	confirmed := confirmedStreamFrames(ctx, frames)
	return func(yield func(map[string]any) bool) {
		var pending map[string]any
		var pendingDiagnostic bool
		var usage any
		hasOutput := false
		for frame := range confirmed {
			diagnostic := frame[nativeOutputDiagnostic] == true
			if diagnostic {
				frame = maps.Clone(frame)
				delete(frame, nativeOutputDiagnostic)
			}
			if !sdkTerminal {
				if !yield(frame) {
					return
				}
				continue
			}
			if frame["error"] != nil {
				if pending != nil && frame[streamInterrupted] != true && !yield(pending) {
					return
				}
				yield(frame)
				return
			}
			if current := frame["usageMetadata"]; current != nil {
				usage = current
			}
			parts := nativeParts(frame)
			finish := nativeFinishReason(frame)
			if finish != "" {
				if pending != nil {
					if finish == "STOP" && hasOutput && !pendingDiagnostic && len(parts) == 0 {
						frame = withNativeParts(frame, nativeParts(pending))
					} else if !yield(pending) {
						return
					}
					pending = nil
					pendingDiagnostic = false
				}
				// Buffered variants can include partial output on their terminal.
				// Give the SDK those Parts separately so they aren't replayed.
				if (finish != "STOP" || diagnostic) && len(parts) > 0 {
					if !yield(nativeContentOnly(frame, parts)) {
						return
					}
					frame = withNativeParts(frame, []any{})
				}
				if frame["usageMetadata"] == nil && usage != nil {
					frame = maps.Clone(frame)
					frame["usageMetadata"] = usage
				}
				yield(frame)
				return
			}
			if len(parts) == 0 {
				continue
			}
			if !diagnostic {
				hasOutput = hasOutput || HasBufferedOutput(frame)
			}
			if pending != nil && !yield(pending) {
				return
			}
			if len(parts) > 1 && !yield(nativeContentOnly(frame, parts[:len(parts)-1])) {
				return
			}
			// Copy the slice slot so a held tail doesn't keep accepted images or
			// tool payloads from the same upstream frame alive.
			pending = nativeContentOnly(frame, []any{parts[len(parts)-1]})
			pendingDiagnostic = diagnostic
		}
		if pending != nil && ctx.Err() == nil {
			yield(pending)
		}
	}
}

func nativeFinishReason(frame map[string]any) string {
	if candidates := pickList(frame, "candidates"); len(candidates) > 0 {
		return pickString(asMap(candidates[0]), "finishReason")
	}
	return ""
}

func nativeParts(frame map[string]any) []any {
	if candidates := pickList(frame, "candidates"); len(candidates) > 0 {
		return pickList(pickMap(asMap(candidates[0]), "content"), "parts")
	}
	return nil
}

func withNativeParts(frame map[string]any, parts []any) map[string]any {
	copyFrame := maps.Clone(frame)
	candidate := maps.Clone(asMap(pickList(frame, "candidates")[0]))
	content := maps.Clone(pickMap(candidate, "content"))
	if content == nil {
		content = map[string]any{"role": "model"}
	}
	content["parts"] = parts
	candidate["content"] = content
	copyFrame["candidates"] = []any{candidate}
	return copyFrame
}

func nativeContentOnly(frame map[string]any, parts []any) map[string]any {
	content := withNativeParts(frame, parts)
	candidate := asMap(pickList(content, "candidates")[0])
	delete(candidate, "finishReason")
	delete(candidate, "safetyRatings")
	delete(content, "usageMetadata")
	return content
}

// RecordNativeStreamSignatures records signatures accepted by the HTTP writer.
func RecordNativeStreamSignatures(ctx context.Context, frame map[string]any) {
	if trace := traceFromContext(ctx); trace != nil {
		for _, part := range nativeParts(frame) {
			pm := asMap(part)
			if signature := pickString(pm, "thoughtSignature"); signature != "" {
				carrier, name, callID := partSignatureCarrier(pm)
				trace.RecordClientOutSig(carrier, "thoughtSignature", signature, callID, name)
			}
		}
	}
}

func FinishNativeSignatureTrace(ctx context.Context) {
	if trace := traceFromContext(ctx); trace != nil {
		trace.EmitInboundLog()
	}
}
