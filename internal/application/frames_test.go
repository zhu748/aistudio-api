package application

// closedFrames prepares the synchronous, already-complete inputs used by
// adapter tests. Tests that exercise live delivery still own their channels.
func closedFrames(frames ...map[string]any) <-chan map[string]any {
	ch := make(chan map[string]any, len(frames))
	for _, frame := range frames {
		ch <- frame
	}
	close(ch)
	return ch
}

// compatFrame is the common single-candidate response fixture. Explicit
// malformed, multi-candidate and metadata cases retain their own shapes.
func compatFrame(finish string, parts ...any) map[string]any {
	return map[string]any{"candidates": []any{map[string]any{
		"finishReason": finish, "content": map[string]any{"parts": parts},
	}}}
}
