package logging

import (
	"container/heap"
	"context"
	"io"
	"os"
	"sync"
)

// Keep a bounded set of shallow pages. No open files or decoded log
// messages are retained. A rotated file can move to another slot without
// changing its offsets, so the slot is assigned at merge time.
const archiveIndexDepth = 500

type archiveFilter struct {
	minRank                                       int
	search, category, requestID, model, accountID string
	asc                                           bool
}
type archiveIndex struct {
	filter archiveFilter
	info   os.FileInfo
	total  int
	items  []archiveLocator
}

var archiveIndexes struct {
	sync.Mutex
	slots [24]archiveIndex
	next  int
}

func cachedArchiveIndex(info os.FileInfo, filter archiveFilter, end int) (archiveIndex, bool) {
	archiveIndexes.Lock()
	defer archiveIndexes.Unlock()
	for _, index := range archiveIndexes.slots {
		if index.info != nil && index.filter == filter && len(index.items) >= min(end, index.total) &&
			info.Size() == index.info.Size() && info.ModTime().Equal(index.info.ModTime()) && os.SameFile(info, index.info) {
			return index, true
		}
	}
	return archiveIndex{}, false
}

func (h *archiveLocators) offer(loc archiveLocator, end int) {
	if len(h.items) < end {
		heap.Push(h, loc)
	} else if end > 0 && h.compare(loc, h.items[0]) < 0 {
		h.items[0] = loc
		heap.Fix(h, 0)
	}
}

func (h *archiveLocators) addFile(ctx context.Context, file *os.File, info os.FileInfo, slot int, filter archiveFilter, end int) (int, error) {
	cacheable := end <= archiveIndexDepth && len(filter.search)+len(filter.category)+len(filter.requestID)+len(filter.model)+len(filter.accountID) <= 1024
	var index archiveIndex
	var hit bool
	if cacheable {
		index, hit = cachedArchiveIndex(info, filter, end)
	}
	if !hit {
		index = archiveIndex{filter: filter, info: info}
		// For deep pages stream directly into the global heap.
		target, limit := h, end
		if cacheable {
			target = &archiveLocators{asc: h.asc}
			limit = archiveIndexDepth
		}
		err := scanArchiveLines(ctx, io.NewSectionReader(file, 0, info.Size()), func(line []byte, offset int64) {
			var entry Entry
			if !decodeArchiveLine(line, &entry) || !matchesEntry(entry, filter.minRank, filter.search, filter.category, filter.requestID, filter.model, filter.accountID) {
				return
			}
			index.total++
			target.offer(archiveLocator{stamp: entry.TSMs, file: slot, offset: offset, size: len(line)}, limit)
		})
		if err != nil || !cacheable {
			return index.total, err
		}
		index.items = target.items
		archiveIndexes.Lock()
		archiveIndexes.slots[archiveIndexes.next] = index
		archiveIndexes.next = (archiveIndexes.next + 1) % len(archiveIndexes.slots)
		archiveIndexes.Unlock()
	}
	for _, loc := range index.items {
		loc.file = slot
		h.offer(loc, end)
	}
	return index.total, nil
}
