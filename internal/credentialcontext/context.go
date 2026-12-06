// Package credentialcontext reads source lines from caller-supplied, safe blob
// commands. It never interprets source, paths, or Git configuration.
package credentialcontext

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxReadBytes    = int64(64 << 20)
	MaxLineBytes    = 64 << 10
	MaxContextBytes = 8 << 20
)

var errReadLimit = errors.New("source_context_read_limit")

// Line is an original source line with only its LF or CRLF terminator removed.
// Invalid UTF-8 is replaced for JSON; overlong text is explicitly truncated.
type Line struct {
	Text      string
	Truncated bool
}

// Read owns Start, stdout, cancellation, and Wait for cmd. The caller must not
// start cmd or set its Stdout. Returned lines remain usable alongside an error.
// Missing lines are absent from the map, including a phantom line after final LF.
// At most MaxContextBytes of line text is retained; excess lines are unavailable.
func Read(ctx context.Context, cmd *exec.Cmd, lines []int) (map[int]Line, error) {
	result, _, err := ReadWithLimit(ctx, cmd, lines, MaxReadBytes)
	return result, err
}

// ReadWithLimit also reports source bytes read, allowing sequential callers to
// enforce a cumulative budget. limit is capped at MaxReadBytes. Reads have an
// additional fixed 30-second ceiling even if the caller omits a deadline.
func ReadWithLimit(ctx context.Context, cmd *exec.Cmd, lines []int, limit int64) (map[int]Line, int64, error) {
	result := map[int]Line{}
	wanted := map[int]bool{}
	for _, line := range lines {
		if line > 0 {
			wanted[line] = true
		}
	}
	if len(wanted) == 0 {
		return result, 0, nil
	}
	if limit > MaxReadBytes {
		limit = MaxReadBytes
	}
	if limit <= 0 {
		return result, 0, errReadLimit
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return result, 0, err
	}
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return result, 0, errors.New("source_context_pipe_failed")
	}
	if err := cmd.Start(); err != nil {
		out.Close()
		return result, 0, errors.New("source_context_start_failed")
	}
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			_ = out.Close()
		case <-done:
		}
	}()
	lr := &io.LimitedReader{R: out, N: limit}
	br := bufio.NewReaderSize(lr, 4096)
	lineNumber, length, retained := 1, 0, 0
	var last byte
	var text []byte
	early := false
	for {
		part, readErr := br.ReadSlice('\n')
		newline := len(part) > 0 && part[len(part)-1] == '\n'
		if newline {
			part = part[:len(part)-1]
		}
		if len(part) > 0 {
			last = part[len(part)-1]
		}
		length += len(part)
		if wanted[lineNumber] && len(text) < MaxLineBytes+1 {
			n := min(len(part), MaxLineBytes+1-len(text))
			text = append(text, part[:n]...)
		}
		// Exhausting the byte budget is not EOF: don't present an unfinished
		// line as complete. Earlier fully read lines can still be returned.
		atEOF := readErr == io.EOF && lr.N > 0
		if newline || atEOF && length > 0 {
			if newline && last == '\r' && length > 0 {
				length--
			}
			if wanted[lineNumber] {
				raw := text[:min(len(text), length, MaxLineBytes)]
				value := strings.ToValidUTF8(string(raw), "\uFFFD")
				truncated := length > MaxLineBytes
				if len(value) > MaxLineBytes {
					end := MaxLineBytes
					for !utf8.RuneStart(value[end]) {
						end--
					}
					value, truncated = value[:end], true
				}
				if len(value) <= MaxContextBytes-retained {
					result[lineNumber] = Line{Text: value, Truncated: truncated}
					retained += len(value)
				}
				delete(wanted, lineNumber)
			}
			if len(wanted) == 0 {
				early = true
				break
			}
			lineNumber++
			length, last = 0, 0
			text = nil
		}
		if readErr != nil && readErr != bufio.ErrBufferFull {
			if lr.N == 0 {
				err = errReadLimit
			} else if readErr != io.EOF {
				err = errors.New("source_context_read_failed")
			}
			break
		}
	}
	if early || err != nil {
		_ = cmd.Process.Kill()
	}
	_ = out.Close()
	waitErr := cmd.Wait()
	close(done)
	<-stopped
	if ctx.Err() != nil {
		return result, limit - lr.N, ctx.Err()
	}
	if err == nil && waitErr != nil && !early {
		err = errors.New("source_context_command_failed")
	}
	return result, limit - lr.N, err
}
