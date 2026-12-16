package logging

import (
	"bytes"
	"cmp"
	"container/heap"
	"context"
	"crypto/sha256"
	"hash"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

// Keep a bounded set of shallow pages. No open files or decoded log
// messages are retained. A rotated file can move to another slot without
// changing its offsets, so the slot is assigned at merge time.
const archiveIndexDepth = 500

type archiveFilter struct {
	entryFilter
	asc bool
}
type archiveIndex struct {
	filter    archiveFilter
	info      os.FileInfo
	total     int
	items     []archiveLocator
	digest    [sha256.Size]byte
	canExtend bool
	lineage   uint64 // inherited only after verifying the whole cached prefix
}

var archiveIndexes struct {
	sync.Mutex
	slots      [24]archiveIndex
	next       int
	generation uint64
}

// Keep one slot per file and filter. Every cached heap covers the first
// min(total, archiveIndexDepth) matches, regardless of the requested page.
func archiveSlotLocked(info os.FileInfo, filter archiveFilter) *archiveIndex {
	for i := range archiveIndexes.slots {
		slot := &archiveIndexes.slots[i]
		if slot.info != nil && slot.filter == filter && os.SameFile(slot.info, info) {
			return slot
		}
	}
	return nil
}

func cachedArchiveIndex(info os.FileInfo, filter archiveFilter) archiveIndex {
	archiveIndexes.Lock()
	defer archiveIndexes.Unlock()
	if index := archiveSlotLocked(info, filter); index != nil {
		return *index
	}
	return archiveIndex{}
}

func rememberArchiveIndex(index archiveIndex) uint64 {
	archiveIndexes.Lock()
	defer archiveIndexes.Unlock()
	if index.canExtend && index.lineage == 0 {
		archiveIndexes.generation++
		index.lineage = archiveIndexes.generation
	}
	slot := archiveSlotLocked(index.info, index.filter)
	if slot == nil {
		slot = &archiveIndexes.slots[archiveIndexes.next]
		archiveIndexes.next = (archiveIndexes.next + 1) % len(archiveIndexes.slots)
	}
	*slot = index
	return index.lineage
}

// Copy the prefix in chunks so cancellation also interrupts verification.
func verifyArchivePrefix(ctx context.Context, file *os.File, index archiveIndex, digest hash.Hash) (bool, error) {
	reader := io.NewSectionReader(file, 0, index.info.Size())
	var buf [32 << 10]byte
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, err := reader.Read(buf[:])
		_, _ = digest.Write(buf[:n])
		if err == io.EOF {
			var sum [sha256.Size]byte
			digest.Sum(sum[:0])
			return sum == index.digest, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func (h *archiveLocators) offer(loc archiveLocator, end int) {
	if len(h.items) < end {
		heap.Push(h, loc)
	} else if h.compare(loc, h.items[0]) < 0 {
		h.items[0] = loc
		heap.Fix(h, 0)
	}
}

// Raw keyword checks can only rule out a match. They run before JSON
// decoding, so a hit in a key, duplicate field or metadata is not enough.
func (f *entryMatcher) archiveMayMatch(line []byte) bool {
	// Don't size scratch space to an unusually large legacy record.
	return len(line) > 64<<10 || bytes.Contains(line, []byte(f.search)) || f.containsLower(line, 0)
}

func (filter archiveFilter) cacheable(end int) bool {
	return end <= archiveIndexDepth && len(filter.search)+len(filter.category)+len(filter.categoryExact)+len(filter.requestID)+len(filter.model)+len(filter.accountID) <= 1024
}

func (h *archiveLocators) addFile(ctx context.Context, file *os.File, info os.FileInfo, slot int, filter archiveFilter, end int, active bool, pinned *archiveIndex) (int, uint64, error) {
	cacheable := filter.cacheable(end)
	var index archiveIndex
	if pinned != nil {
		index = *pinned
	} else if cacheable {
		index = cachedArchiveIndex(info, filter)
	}
	if index.info == nil || index.info.Size() != info.Size() || !index.info.ModTime().Equal(info.ModTime()) {
		prefix := index
		index = archiveIndex{filter: filter, info: info}
		// For deep pages stream directly into the global heap. A cached heap
		// has no file slot because rotation can move it between queries.
		target, limit, locatorFile := h, end, slot
		if cacheable {
			target = &archiveLocators{asc: h.asc}
			limit, locatorFile = archiveIndexDepth, 0
		}

		var digest hash.Hash
		var start int64
		if cacheable && active {
			digest = sha256.New()
			if prefix.canExtend && prefix.info.Size() < info.Size() {
				matched, err := verifyArchivePrefix(ctx, file, prefix, digest)
				if err != nil {
					return 0, 0, err
				}
				if matched {
					start = prefix.info.Size()
					index.total = prefix.total
					index.lineage = prefix.lineage
					target.items = slices.Clone(prefix.items)
				} else {
					digest.Reset()
				}
			}
		}

		var reader io.Reader = io.NewSectionReader(file, start, info.Size()-start)
		if digest != nil {
			reader = io.TeeReader(reader, digest)
		}
		// Exact IDs and normalized model names must occur literally in an
		// unescaped row. Fall back to JSON decoding for escapes and U+FFFD
		// (which the decoder can produce from invalid UTF-8).
		literal := cmp.Or(filter.requestID, filter.accountID, filter.model)
		if strings.ContainsRune(literal, utf8.RuneError) {
			literal = ""
		}
		matcher := entryMatcher{entryFilter: filter.entryFilter}
		// Stop prefiltering dense searches (e.g. INFO) that would
		// otherwise pay twice to check almost every line.
		const denseLimit = 16
		candidates := 0
		var entry Entry
		err := scanArchiveLines(ctx, reader, func(line []byte, offset int64) {
			if len(line) > 0 {
				index.canExtend = line[len(line)-1] == '\n'
			}
			checkKeyword := filter.search != "" && candidates < denseLimit
			if (literal != "" || checkKeyword) && bytes.IndexByte(line, '\\') < 0 {
				if literal != "" && !bytes.Contains(line, []byte(literal)) {
					return
				}
				// Every searchable field is a decoded string. Without JSON
				// escapes a hit must also occur in the lowercased raw row.
				if checkKeyword {
					if !matcher.archiveMayMatch(line) {
						candidates = 0
						return
					}
					candidates++
				}
			}
			// Decode into reusable storage, clearing omitted fields between
			// records so partial legacy rows cannot inherit metadata.
			entry = Entry{}
			if !decodeArchiveLine(line, &entry) || !matcher.matches(&entry) {
				return
			}
			index.total++
			target.offer(archiveLocator{stamp: entry.TSMs, file: locatorFile, offset: start + offset, size: len(line)}, limit)
		})
		if err != nil || !cacheable {
			return index.total, 0, err
		}
		index.canExtend = digest != nil && index.canExtend
		if index.canExtend {
			digest.Sum(index.digest[:0])
		} else {
			index.lineage = 0
		}
		index.items = target.items

		index.lineage = rememberArchiveIndex(index)
	}
	for _, loc := range index.items {
		loc.file = slot
		h.offer(loc, end)
	}
	return index.total, index.lineage, nil
}
