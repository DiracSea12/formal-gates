package host

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
)

// CompleteTranscriptPrefix excludes only an unfinished final JSONL record.
// Complete records, including a final record without a newline, stay intact.
func CompleteTranscriptPrefix(body []byte) []byte {
	tail := bytes.LastIndexByte(body, '\n') + 1
	if tail < len(body) {
		var value json.RawMessage
		if errors.Is(json.NewDecoder(bytes.NewReader(body[tail:])).Decode(&value), io.ErrUnexpectedEOF) {
			return body[:tail]
		}
	}
	return body
}

// TranscriptMeter measures the transcript bytes written to it within the
// boundary of CompleteTranscriptPrefix, without retaining earlier records.
type TranscriptMeter struct {
	size, prefixSize     int64
	prefix               hash.Hash
	pending              []byte
	lastOffset, lastSize int64
}

func NewTranscriptMeter() *TranscriptMeter {
	return &TranscriptMeter{prefix: sha256.New()}
}

func (meter *TranscriptMeter) Write(data []byte) (int, error) {
	written := len(data)
	meter.size += int64(written)
	for {
		end := bytes.IndexByte(data, '\n') + 1
		if end == 0 {
			break
		}
		meter.complete(data[:end])
		data = data[end:]
	}
	meter.pending = append(meter.pending, data...)
	return written, nil
}

// Close settles the unterminated final record once every byte is written.
func (meter *TranscriptMeter) Close() error {
	if len(CompleteTranscriptPrefix(meter.pending)) != 0 {
		meter.complete(nil)
	}
	return nil
}

// complete adds the pending bytes and the rest of their record to the prefix.
func (meter *TranscriptMeter) complete(rest []byte) {
	size := int64(len(meter.pending) + len(rest))
	if len(bytes.TrimSpace(meter.pending)) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		meter.lastOffset, meter.lastSize = meter.prefixSize, size
	}
	meter.prefix.Write(meter.pending)
	meter.prefix.Write(rest)
	meter.prefixSize += size
	meter.pending = meter.pending[:0]
}

// Size reports every byte written.
func (meter *TranscriptMeter) Size() int64 {
	return meter.size
}

// Prefix reports the size and digest of the complete prefix after Close.
func (meter *TranscriptMeter) Prefix() (int64, [sha256.Size]byte) {
	var digest [sha256.Size]byte
	meter.prefix.Sum(digest[:0])
	return meter.prefixSize, digest
}

// Last reports the offset and size of the final non-blank record of the
// complete prefix after Close.
func (meter *TranscriptMeter) Last() (int64, int64) {
	return meter.lastOffset, meter.lastSize
}

// newTranscriptRecords scans the complete prefix of a transcript without
// retaining earlier records. Each token keeps its line terminator; meter,
// when set, receives every token.
func newTranscriptRecords(reader io.Reader, meter *TranscriptMeter) *bufio.Scanner {
	records := bufio.NewScanner(reader)
	records.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		record := data
		if end := bytes.IndexByte(data, '\n'); end >= 0 {
			record = data[:end+1]
		} else if !atEOF || len(data) == 0 {
			return 0, nil, nil
		} else if len(CompleteTranscriptPrefix(data)) == 0 {
			return len(data), nil, nil
		}
		if meter != nil {
			meter.Write(record)
		}
		return len(record), record, nil
	})
	return records
}

// scanTranscriptTail visits complete JSONL records newest first, each with its
// file offset. The final record counts as complete under the same rule as
// CompleteTranscriptPrefix, with or without a newline. It pauses at the
// caller's native boundary without reading older conversation history.
// Each read is at least as long as the partial record it extends, so a record
// spanning many blocks is copied a bounded number of times.
func scanTranscriptTail(file io.ReaderAt, size int64, visit func(line []byte, offset int64) bool) error {
	const blockSize = 64 * 1024
	var leading []byte
	atEnd := true
	// emit visits one record; the final record is skipped while unfinished.
	emit := func(record []byte, offset int64) bool {
		if len(record) == 0 || atEnd && len(CompleteTranscriptPrefix(record)) == 0 {
			return true
		}
		return visit(record, offset)
	}
	for size > 0 {
		start := max(0, size-max(blockSize, int64(len(leading))))
		block := make([]byte, size-start, size-start+int64(len(leading)))
		if _, err := file.ReadAt(block, start); err != nil {
			return err
		}
		block = append(block, leading...)
		for {
			boundary := bytes.LastIndexByte(block, '\n')
			if boundary < 0 {
				break
			}
			if !emit(block[boundary+1:], start+int64(boundary)+1) {
				return nil
			}
			atEnd = false
			block = block[:boundary]
		}
		if start == 0 {
			emit(block, 0)
		}
		leading, size = block, start
	}
	return nil
}

// scanTranscriptLines reads the transcript and invokes fn for every
// non-blank line. The callback parses each line and reports whether it carried
// usable usage; the shared structural failure is returned when no line did.
// Scanner errors are returned as-is.
func scanTranscriptLines(reader io.Reader, fn func(line []byte) bool) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
	parsed := false
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if fn(line) {
			parsed = true
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if !parsed {
		return fmt.Errorf("transcript contains no parseable token usage")
	}
	return nil
}
