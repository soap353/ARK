// zim_search.go handles fast offline search, Table-of-Contents (TOC) pagination,
// flexible article lookup, and plain-text extraction across local .zim archives.
package web

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ark/internal/ai"
)

func isLikelyAssetURL(u string) bool {
	if u == "" {
		return true
	}
	if strings.HasPrefix(u, "-/") || strings.HasPrefix(u, "I/") || strings.HasPrefix(u, "M/") || strings.HasPrefix(u, "X/") || strings.HasPrefix(u, "_") {
		return true
	}
	low := strings.ToLower(u)
	for _, ext := range []string{".css", ".js", ".mjs", ".png", ".jpg", ".jpeg", ".gif", ".svg", ".webp", ".ico", ".woff", ".woff2", ".ttf", ".otf", ".eot", ".json", ".map", ".mp3", ".mp4", ".webm", ".ogg", ".wav", ".pdf", ".xml"} {
		if strings.HasSuffix(low, ext) {
			return true
		}
	}
	return false
}

func (a *zimArchive) isSearchableArticle(ns, wantNS byte, mimeID uint16, urlStr string) bool {
	if ns != wantNS {
		return false
	}
	if mimeID == 0xffff {
		return !isLikelyAssetURL(urlStr)
	}
	if mimeID >= 0xfffd || int(mimeID) >= len(a.mimes) {
		return false
	}
	return strings.HasPrefix(strings.ToLower(a.mimes[mimeID]), "text/html")
}

func (a *zimArchive) buildSmallTitleIndexLocked() {
	if a.titlesBuilt || a.hdr.ArticleCount == 0 || a.hdr.ArticleCount > 40000 {
		a.titlesBuilt = true
		return
	}
	wantNS := byte('C')
	if a.hdr.MajorVersion < 6 {
		wantNS = 'A'
	}
	if f, err := os.Open(a.path); err == nil {
		urlPtrs := make([]uint64, a.hdr.ArticleCount)
		if _, err := f.Seek(int64(a.hdr.URLPtrPos), io.SeekStart); err == nil {
			if err := binary.Read(bufio.NewReaderSize(f, 64*1024), binary.LittleEndian, urlPtrs); err == nil {
				sort.Slice(urlPtrs, func(i, j int) bool { return urlPtrs[i] < urlPtrs[j] })
				br := bufio.NewReaderSize(f, 256*1024)
				var curPos uint64 = ^uint64(0)
				var fixed [16]byte
				for _, ptr := range urlPtrs {
					if curPos != ptr {
						if ptr > curPos && ptr-curPos <= 64*1024 {
							n, derr := br.Discard(int(ptr - curPos))
							curPos += uint64(n)
							if derr != nil || curPos != ptr {
								curPos = ^uint64(0)
							}
						}
						if curPos != ptr {
							if _, err := f.Seek(int64(ptr), io.SeekStart); err != nil {
								curPos = ^uint64(0)
								continue
							}
							br.Reset(f)
							curPos = ptr
						}
					}
					if _, err := io.ReadFull(br, fixed[:2]); err != nil {
						curPos = ^uint64(0)
						continue
					}
					curPos += 2
					mimeID := binary.LittleEndian.Uint16(fixed[:2])
					if mimeID == 0xfffd || mimeID == 0xfffe {
						continue
					}
					hdrRest := 14
					if mimeID == 0xffff {
						hdrRest = 10
					}
					if _, err := io.ReadFull(br, fixed[2:2+hdrRest]); err != nil {
						curPos = ^uint64(0)
						continue
					}
					curPos += uint64(hdrRest)
					ns := fixed[3]
					uStr, err := br.ReadString(0)
					if err != nil {
						curPos = ^uint64(0)
						continue
					}
					curPos += uint64(len(uStr))
					uStr = strings.TrimSuffix(uStr, "\x00")
					tStr, err := br.ReadString(0)
					if err != nil {
						curPos = ^uint64(0)
						continue
					}
					curPos += uint64(len(tStr))
					tStr = strings.TrimSuffix(tStr, "\x00")
					if tStr == "" {
						tStr = uStr
					}
					if a.isSearchableArticle(ns, wantNS, mimeID, uStr) {
						a.titles = append(a.titles, zimTitleRecord{ns: ns, url: uStr, title: tStr})
					}
				}
			}
		}
		_ = f.Close()
	}
	a.titlesBuilt = true
}

func (a *zimArchive) searchTitles(query string, limit int) []zimTitleRecord {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	terms := strings.Fields(q)
	if len(terms) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = 40
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.hdr.ArticleCount > 40000 {
		if a.ensureFlatTitleCacheLocked() {
			return a.searchFlatTitlesLocked(q, terms, limit)
		}
		if a.hasValidTitlePtr() {
			return a.searchLargeZIMByTitlePtr(q, terms, limit)
		}
		return a.scanTitlesStreaming(q, terms, limit)
	}

	a.buildSmallTitleIndexLocked()
	return rankZIMTitleMatches(a.titles, q, terms, limit)
}

func isWordBoundaryPrefix(low, q string) bool {
	if !strings.HasPrefix(low, q) {
		return false
	}
	if len(low) == len(q) {
		return true
	}
	next := low[len(q)]
	return !(next >= 'a' && next <= 'z' || next >= '0' && next <= '9')
}

func sortZIMRankedSlice(s []zimTitleRecord) {
	sort.Slice(s, func(i, j int) bool {
		li, lj := len(s[i].title), len(s[j].title)
		if li != lj {
			return li < lj
		}
		ti, tj := strings.ToLower(s[i].title), strings.ToLower(s[j].title)
		if ti != tj {
			return ti < tj
		}
		return s[i].url < s[j].url
	})
}

func matchZIMTitleTerms(lowTitle, lowURL string, terms []string) bool {
	for _, t := range terms {
		if !strings.Contains(lowTitle, t) && !strings.Contains(lowURL, t) {
			return false
		}
	}
	return true
}

func rankZIMTitleMatches(candidates []zimTitleRecord, q string, terms []string, limit int) []zimTitleRecord {
	var exact, wordPrefix, prefix, phrase, wordMatch []zimTitleRecord
	seen := make(map[string]bool, len(candidates))
	for _, rec := range candidates {
		if seen[rec.url] {
			continue
		}
		low := strings.ToLower(rec.title)
		lowURL := strings.ToLower(strings.ReplaceAll(rec.url, "_", " "))
		if !matchZIMTitleTerms(low, lowURL, terms) {
			continue
		}
		seen[rec.url] = true
		switch {
		case low == q || lowURL == q:
			exact = append(exact, rec)
		case isWordBoundaryPrefix(low, q) || isWordBoundaryPrefix(lowURL, q):
			wordPrefix = append(wordPrefix, rec)
		case strings.HasPrefix(low, q) || strings.HasPrefix(lowURL, q):
			prefix = append(prefix, rec)
		case strings.Contains(low, q) || strings.Contains(lowURL, q):
			phrase = append(phrase, rec)
		default:
			wordMatch = append(wordMatch, rec)
		}
	}
	sortZIMRankedSlice(exact)
	sortZIMRankedSlice(wordPrefix)
	sortZIMRankedSlice(prefix)
	sortZIMRankedSlice(phrase)
	sortZIMRankedSlice(wordMatch)

	out := make([]zimTitleRecord, 0, limit)
	for _, bucket := range [][]zimTitleRecord{exact, wordPrefix, prefix, phrase, wordMatch} {
		if len(out) >= limit {
			break
		}
		out = append(out, bucket...)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func titleCaseQuery(s string) string {
	parts := strings.Fields(s)
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

// searchLargeZIMByTitlePtr uses O(log N) binary search over TitlePtrPos so multi-million-entry
// ZIM files return ranked exact, redirect, prefix, and multi-term matches in milliseconds with ~0 RAM.
func (a *zimArchive) searchLargeZIMByTitlePtr(q string, terms []string, limit int) []zimTitleRecord {
	f, err := os.Open(a.path)
	if err != nil {
		return nil
	}
	defer f.Close()

	n := int(a.hdr.ArticleCount)
	wantNS := byte('C')
	if a.hdr.MajorVersion < 6 {
		wantNS = 'A'
	}

	probeSeeds := []string{q}
	if len(terms) > 0 && terms[0] != q {
		probeSeeds = append(probeSeeds, terms[0])
	}
	var probes []string
	seenProbe := make(map[string]bool)
	addProbe := func(s string) {
		if s != "" && !seenProbe[s] {
			seenProbe[s] = true
			probes = append(probes, s)
		}
	}
	for _, s := range probeSeeds {
		addProbe(s)
		addProbe(strings.ToUpper(s[:1]) + s[1:])
		addProbe(titleCaseQuery(s))
		addProbe(strings.ToUpper(s))
	}

	seenURL := make(map[string]bool)
	var collected []zimTitleRecord
	addEntry := func(e zimResolvedEntry) {
		if !a.isSearchableArticle(e.ns, wantNS, e.mimeID, e.url) {
			return
		}
		key := string(e.ns) + ":" + e.url
		if seenURL[key] {
			return
		}
		low := strings.ToLower(e.title)
		lowURL := strings.ToLower(strings.ReplaceAll(e.url, "_", " "))
		if !matchZIMTitleTerms(low, lowURL, terms) {
			return
		}
		seenURL[key] = true
		collected = append(collected, zimTitleRecord{ns: e.ns, url: e.url, title: e.title})
	}

	collectWindow := func(pos int, capCount int) {
		start := pos - 160
		if start < 0 {
			start = 0
		}
		end := pos + 1800
		if end > n {
			end = n
		}
		for i := start; i < end && len(collected) < capCount; i++ {
			urlIdx, err := a.readTitleEntryIdx(f, uint32(i))
			if err != nil {
				continue
			}
			e, err := a.readEntryAt(f, urlIdx)
			if err != nil || e.ns != wantNS {
				continue
			}
			addEntry(e)
		}
	}

	maxCollect := limit * 16
	if maxCollect < 400 {
		maxCollect = 400
	}
	// Run both case-folded binary search (libzim modern) and exact ASCII binary search (legacy libzim)
	for _, s := range probeSeeds {
		if len(collected) >= maxCollect {
			break
		}
		lowS := strings.ToLower(s)
		pos := sort.Search(n, func(i int) bool {
			urlIdx, err := a.readTitleEntryIdx(f, uint32(i))
			if err != nil {
				return false
			}
			e, err := a.readEntryAt(f, urlIdx)
			if err != nil {
				return false
			}
			if e.ns != wantNS {
				return e.ns > wantNS
			}
			return strings.ToLower(e.title) >= lowS
		})
		collectWindow(pos, maxCollect)
	}
	for _, p := range probes {
		if len(collected) >= maxCollect {
			break
		}
		pos := sort.Search(n, func(i int) bool {
			urlIdx, err := a.readTitleEntryIdx(f, uint32(i))
			if err != nil {
				return false
			}
			e, err := a.readEntryAt(f, urlIdx)
			if err != nil {
				return false
			}
			if e.ns != wantNS {
				return e.ns > wantNS
			}
			return e.title >= p
		})
		collectWindow(pos, maxCollect)
	}

	return rankZIMTitleMatches(collected, q, terms, limit)
}

const (
	maxFlatTitlesPerArchive = 48 << 20 // 48 MiB cap per archive (fits full 877k wikipedia_en_top_mini)
	maxFlatTitlesGlobal     = 64 << 20 // 64 MiB total RAM budget across all open ZIMs
)

func evictFlatTitleCaches(keep *zimArchive) {
	zimCacheMu.Lock()
	var archives []*zimArchive
	for _, z := range zimCache {
		if z != nil && z != keep {
			archives = append(archives, z)
		}
	}
	zimCacheMu.Unlock()

	type entry struct {
		z      *zimArchive
		size   int
		usedAt time.Time
	}
	total := len(keep.flatTitles)
	var list []entry
	for _, z := range archives {
		if !z.mu.TryLock() {
			continue
		}
		sz := len(z.flatTitles)
		used := z.flatTitleUsedAt
		z.mu.Unlock()
		if sz > 0 {
			total += sz
			list = append(list, entry{z: z, size: sz, usedAt: used})
		}
	}
	if total <= maxFlatTitlesGlobal {
		return
	}
	sort.Slice(list, func(i, j int) bool { return list[i].usedAt.Before(list[j].usedAt) })
	for _, item := range list {
		if total <= maxFlatTitlesGlobal {
			break
		}
		if item.z.mu.TryLock() {
			total -= len(item.z.flatTitles)
			item.z.flatTitles = nil
			item.z.flatTitlesBuilt = false
			item.z.mu.Unlock()
		}
	}
}

// ensureFlatTitleCacheLocked builds a compact, pointer-free byte buffer of searchable titles
// (0 bytes on disk, ~7-10 MiB RAM for 223k Wikipedia articles) so subsequent searches run in <5ms.
func (a *zimArchive) ensureFlatTitleCacheLocked() bool {
	if a.flatTitlesBuilt && len(a.flatTitles) > 0 {
		a.flatTitleUsedAt = time.Now()
		return true
	}
	if a.flatTitlesSkip {
		return false
	}

	f, err := os.Open(a.path)
	if err != nil {
		return false
	}
	defer f.Close()

	n := int(a.hdr.ArticleCount)
	if n == 0 {
		return false
	}
	urlPtrs := make([]uint64, n)
	if _, err := f.Seek(int64(a.hdr.URLPtrPos), io.SeekStart); err != nil {
		return false
	}
	if err := binary.Read(bufio.NewReaderSize(f, 128*1024), binary.LittleEndian, urlPtrs); err != nil {
		return false
	}
	sort.Slice(urlPtrs, func(i, j int) bool { return urlPtrs[i] < urlPtrs[j] })

	wantNS := byte('C')
	if a.hdr.MajorVersion < 6 {
		wantNS = 'A'
	}

	br := bufio.NewReaderSize(f, 512*1024)
	var curPos uint64 = ^uint64(0)
	var fixed [16]byte
	var buf bytes.Buffer
	buf.Grow(min(n*24, 4<<20))

	sanitizeField := func(s string) string {
		if strings.IndexAny(s, "\t\n\r") == -1 {
			return s
		}
		return strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(s)
	}

	for _, ptr := range urlPtrs {
		if curPos != ptr {
			if ptr > curPos && ptr-curPos <= 64*1024 {
				disc, derr := br.Discard(int(ptr - curPos))
				curPos += uint64(disc)
				if derr != nil || curPos != ptr {
					curPos = ^uint64(0)
				}
			}
			if curPos != ptr {
				if _, err := f.Seek(int64(ptr), io.SeekStart); err != nil {
					curPos = ^uint64(0)
					continue
				}
				br.Reset(f)
				curPos = ptr
			}
		}
		if _, err := io.ReadFull(br, fixed[:2]); err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += 2
		mimeID := binary.LittleEndian.Uint16(fixed[:2])
		if mimeID == 0xfffd || mimeID == 0xfffe {
			continue
		}
		hdrRest := 14
		if mimeID == 0xffff {
			hdrRest = 10
		}
		if _, err := io.ReadFull(br, fixed[2:2+hdrRest]); err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += uint64(hdrRest)
		ns := fixed[3]
		uBytes, err := br.ReadBytes(0)
		if err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += uint64(len(uBytes))
		tBytes, err := br.ReadBytes(0)
		if err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += uint64(len(tBytes))

		uStr := string(bytes.TrimSuffix(uBytes, []byte{0}))
		if !a.isSearchableArticle(ns, wantNS, mimeID, uStr) {
			continue
		}
		tStr := string(bytes.TrimSuffix(tBytes, []byte{0}))
		if tStr == "" {
			tStr = uStr
		}
		tClean := sanitizeField(tStr)
		uClean := sanitizeField(uStr)
		low := strings.ToLower(tClean)

		buf.WriteString(low)
		buf.WriteByte('\t')
		buf.WriteString(tClean)
		buf.WriteByte('\t')
		// Omit URL when it is the standard underscore form of the title (saves ~35% RAM on Wikipedia).
		if strings.ReplaceAll(tClean, " ", "_") != uClean {
			buf.WriteString(uClean)
		}
		buf.WriteByte('\n')

		if buf.Len() > maxFlatTitlesPerArchive {
			a.flatTitlesSkip = true
			return false
		}
	}

	if buf.Len() == 0 {
		a.flatTitlesSkip = true
		return false
	}
	a.flatTitles = buf.Bytes()
	a.flatTitleNS = wantNS
	a.flatTitlesBuilt = true
	a.flatTitleUsedAt = time.Now()
	evictFlatTitleCaches(a)
	return true
}

func (a *zimArchive) searchFlatTitlesLocked(q string, terms []string, limit int) []zimTitleRecord {
	buf := a.flatTitles
	if len(buf) == 0 {
		return nil
	}
	// Scan using the longest query term via Go's SIMD bytes.Index to skip non-matching lines at memory bandwidth.
	anchorStr := terms[0]
	for _, t := range terms[1:] {
		if len(t) > len(anchorStr) {
			anchorStr = t
		}
	}
	anchor := []byte(anchorStr)

	var exact, wordPrefix, prefix, phrase, wordMatch []zimTitleRecord
	seen := make(map[string]bool)
	const maxBucket = 4000

	pos := 0
	for pos < len(buf) {
		idx := bytes.Index(buf[pos:], anchor)
		if idx < 0 {
			break
		}
		hitPos := pos + idx
		lineStart := bytes.LastIndexByte(buf[:hitPos], '\n') + 1
		lineEndRel := bytes.IndexByte(buf[hitPos:], '\n')
		var lineEnd int
		if lineEndRel < 0 {
			lineEnd = len(buf)
		} else {
			lineEnd = hitPos + lineEndRel
		}
		pos = lineEnd + 1

		line := buf[lineStart:lineEnd]
		tab1 := bytes.IndexByte(line, '\t')
		if tab1 < 0 {
			continue
		}
		rest := line[tab1+1:]
		tab2 := bytes.IndexByte(rest, '\t')
		if tab2 < 0 {
			continue
		}
		low := string(line[:tab1])
		origTitle := string(rest[:tab2])
		uStr := string(rest[tab2+1:])
		if uStr == "" {
			uStr = strings.ReplaceAll(origTitle, " ", "_")
		}
		lowURL := low
		if rest[tab2+1:] != nil && len(rest[tab2+1:]) > 0 {
			lowURL = strings.ToLower(strings.ReplaceAll(uStr, "_", " "))
		}
		if !matchZIMTitleTerms(low, lowURL, terms) {
			continue
		}
		if seen[uStr] {
			continue
		}
		seen[uStr] = true
		rec := zimTitleRecord{ns: a.flatTitleNS, url: uStr, title: origTitle}
		switch {
		case low == q || lowURL == q:
			if len(exact) < maxBucket {
				exact = append(exact, rec)
			}
		case isWordBoundaryPrefix(low, q) || isWordBoundaryPrefix(lowURL, q):
			if len(wordPrefix) < maxBucket {
				wordPrefix = append(wordPrefix, rec)
			}
		case strings.HasPrefix(low, q) || strings.HasPrefix(lowURL, q):
			if len(prefix) < maxBucket {
				prefix = append(prefix, rec)
			}
		case strings.Contains(low, q) || strings.Contains(lowURL, q):
			if len(phrase) < maxBucket {
				phrase = append(phrase, rec)
			}
		default:
			if len(wordMatch) < maxBucket {
				wordMatch = append(wordMatch, rec)
			}
		}
	}

	sortZIMRankedSlice(exact)
	sortZIMRankedSlice(wordPrefix)
	sortZIMRankedSlice(prefix)
	sortZIMRankedSlice(phrase)
	sortZIMRankedSlice(wordMatch)

	out := make([]zimTitleRecord, 0, limit)
	for _, bucket := range [][]zimTitleRecord{exact, wordPrefix, prefix, phrase, wordMatch} {
		if len(out) >= limit {
			break
		}
		out = append(out, bucket...)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// scanTitlesStreaming searches large v6.3 ZIM files that omit TitlePtrPos (0xffffffffffffffff)
// using a full sequential buffered scan (~130ms for ~877k entries) without pinning all titles in RAM.
func (a *zimArchive) scanTitlesStreaming(q string, terms []string, limit int) []zimTitleRecord {
	f, err := os.Open(a.path)
	if err != nil {
		return nil
	}
	defer f.Close()

	n := int(a.hdr.ArticleCount)
	if n == 0 {
		return nil
	}
	urlPtrs := make([]uint64, n)
	if _, err := f.Seek(int64(a.hdr.URLPtrPos), io.SeekStart); err != nil {
		return nil
	}
	if err := binary.Read(bufio.NewReaderSize(f, 128*1024), binary.LittleEndian, urlPtrs); err != nil {
		return nil
	}
	sort.Slice(urlPtrs, func(i, j int) bool { return urlPtrs[i] < urlPtrs[j] })

	wantNS := byte('C')
	if a.hdr.MajorVersion < 6 {
		wantNS = 'A'
	}

	br := bufio.NewReaderSize(f, 512*1024)
	var curPos uint64 = ^uint64(0)
	var fixed [16]byte
	var exact, wordPrefix, prefix, phrase, wordMatch []zimTitleRecord
	seen := make(map[string]bool)
	const maxBucket = 4000

	for _, ptr := range urlPtrs {
		if curPos != ptr {
			if ptr > curPos && ptr-curPos <= 64*1024 {
				disc, derr := br.Discard(int(ptr - curPos))
				curPos += uint64(disc)
				if derr != nil || curPos != ptr {
					curPos = ^uint64(0)
				}
			}
			if curPos != ptr {
				if _, err := f.Seek(int64(ptr), io.SeekStart); err != nil {
					curPos = ^uint64(0)
					continue
				}
				br.Reset(f)
				curPos = ptr
			}
		}
		if _, err := io.ReadFull(br, fixed[:2]); err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += 2
		mimeID := binary.LittleEndian.Uint16(fixed[:2])
		if mimeID == 0xfffd || mimeID == 0xfffe {
			continue
		}
		hdrRest := 14
		if mimeID == 0xffff {
			hdrRest = 10
		}
		if _, err := io.ReadFull(br, fixed[2:2+hdrRest]); err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += uint64(hdrRest)
		ns := fixed[3]
		uBytes, err := br.ReadBytes(0)
		if err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += uint64(len(uBytes))
		tBytes, err := br.ReadBytes(0)
		if err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += uint64(len(tBytes))

		uStr := string(bytes.TrimSuffix(uBytes, []byte{0}))
		if !a.isSearchableArticle(ns, wantNS, mimeID, uStr) {
			continue
		}
		tStr := string(bytes.TrimSuffix(tBytes, []byte{0}))
		if tStr == "" {
			tStr = uStr
		}
		low := strings.ToLower(tStr)
		lowURL := strings.ToLower(strings.ReplaceAll(uStr, "_", " "))
		if !matchZIMTitleTerms(low, lowURL, terms) || seen[uStr] {
			continue
		}
		seen[uStr] = true
		rec := zimTitleRecord{ns: ns, url: uStr, title: tStr}
		switch {
		case low == q || lowURL == q:
			exact = append(exact, rec)
		case isWordBoundaryPrefix(low, q) || isWordBoundaryPrefix(lowURL, q):
			if len(wordPrefix) < maxBucket {
				wordPrefix = append(wordPrefix, rec)
			}
		case strings.HasPrefix(low, q) || strings.HasPrefix(lowURL, q):
			if len(prefix) < maxBucket {
				prefix = append(prefix, rec)
			}
		case strings.Contains(low, q) || strings.Contains(lowURL, q):
			if len(phrase) < maxBucket {
				phrase = append(phrase, rec)
			}
		default:
			if len(wordMatch) < maxBucket {
				wordMatch = append(wordMatch, rec)
			}
		}
	}

	sortZIMRankedSlice(exact)
	sortZIMRankedSlice(wordPrefix)
	sortZIMRankedSlice(prefix)
	sortZIMRankedSlice(phrase)
	sortZIMRankedSlice(wordMatch)

	out := make([]zimTitleRecord, 0, limit)
	for _, bucket := range [][]zimTitleRecord{exact, wordPrefix, prefix, phrase, wordMatch} {
		if len(out) >= limit {
			break
		}
		out = append(out, bucket...)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

var zimPathSpecialReplacer = strings.NewReplacer(
	"%", "%25",
	"?", "%3F",
	"#", "%23",
	" ", "%20",
	"\"", "%22",
	"<", "%3C",
	">", "%3E",
)

func escapeZIMURLPath(raw string) string {
	raw = strings.TrimPrefix(raw, "/")
	if raw == "" {
		return ""
	}
	return zimPathSpecialReplacer.Replace(raw)
}

func buildZIMArticleHref(stem string, ns byte, entryURL string) string {
	return fmt.Sprintf("/read/zim/%s/%c/%s", url.PathEscape(stem), ns, escapeZIMURLPath(entryURL))
}

func isNonMainTOCEntry(uStr, tStr string) bool {
	if isLikelyAssetURL(uStr) {
		return true
	}
	lowURL := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(uStr), "/"))
	if lowURL == "" {
		return true
	}
	for _, pref := range []string{"noscript/", "_zim_static/", "_res_/", "assets/", "static/", "_mw_/"} {
		if strings.HasPrefix(lowURL, pref) || strings.Contains(lowURL, "/"+pref) {
			return true
		}
	}
	if lowURL == "404" || lowURL == "404.html" || strings.HasSuffix(lowURL, "/404.html") || strings.HasSuffix(lowURL, "/404") {
		return true
	}
	lowTitle := strings.ToLower(strings.TrimSpace(tStr))
	if lowTitle == "404" || lowTitle == "404 not found" || lowTitle == "page not found" || lowTitle == "not found" {
		return true
	}
	return false
}

func isMetaRefreshRedirectBlob(blob []byte) bool {
	if len(blob) == 0 || len(blob) >= 2048 {
		return false
	}
	low := bytes.ToLower(blob)
	return bytes.Contains(low, []byte("http-equiv=\"refresh\"")) ||
		bytes.Contains(low, []byte("http-equiv='refresh'")) ||
		bytes.Contains(low, []byte("http-equiv=refresh"))
}

func isWebFileOrGutenbergURL(u string) bool {
	low := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u), "/"))
	for _, ext := range []string{".html", ".htm", ".php", ".xhtml"} {
		if strings.HasSuffix(low, ext) {
			return true
		}
	}
	if slash := strings.IndexByte(low, '/'); slash > 0 && strings.Contains(low[:slash], ".") {
		return true
	}
	if dot := strings.LastIndexByte(low, '.'); dot > 3 {
		tail := low[dot+1:]
		allDigits := len(tail) > 0
		for i := 0; i < len(tail); i++ {
			if tail[i] < '0' || tail[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return true
		}
	}
	return false
}

func humanizeZIMURLTitle(rawURL string) string {
	u := strings.TrimSuffix(strings.TrimSpace(rawURL), "/")
	if idx := strings.IndexAny(u, "?#"); idx != -1 {
		u = u[:idx]
	}
	parts := strings.Split(u, "/")
	seg := ""
	for i := len(parts) - 1; i >= 0; i-- {
		p := strings.TrimSpace(parts[i])
		if p == "" {
			continue
		}
		low := strings.ToLower(p)
		if (low == "index.html" || low == "index.htm" || low == "index.php" || low == "index") && i > 0 {
			continue
		}
		seg = p
		break
	}
	if seg == "" {
		return "Main Page"
	}
	for _, ext := range []string{".html", ".htm", ".php", ".xhtml"} {
		if strings.HasSuffix(strings.ToLower(seg), ext) {
			seg = seg[:len(seg)-len(ext)]
			break
		}
	}
	// Strip trailing numeric Gutenberg ID suffix like ".50336" if preceded by a title
	if dot := strings.LastIndexByte(seg, '.'); dot > 3 {
		tail := seg[dot+1:]
		allDigits := len(tail) > 0
		for i := 0; i < len(tail); i++ {
			if tail[i] < '0' || tail[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			seg = seg[:dot]
		}
	}
	if unesc, err := url.PathUnescape(seg); err == nil && unesc != "" {
		seg = unesc
	}
	seg = strings.ReplaceAll(seg, "_", " ")
	seg = strings.ReplaceAll(seg, "-", " ")
	seg = strings.TrimSpace(seg)
	if seg == "" || strings.EqualFold(seg, "index") {
		return "Main Page"
	}
	// Title-case if all lowercase
	if seg == strings.ToLower(seg) {
		words := strings.Fields(seg)
		for i, w := range words {
			if len(w) > 0 {
				words[i] = strings.ToUpper(w[:1]) + w[1:]
			}
		}
		seg = strings.Join(words, " ")
	}
	return seg
}

func tocSortCategory(title string, isFront bool) int {
	if isFront {
		return 0
	}
	s := strings.TrimSpace(title)
	if s == "" {
		return 3
	}
	c := s[0]
	if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
		return 1
	}
	if c >= '0' && c <= '9' {
		return 2
	}
	return 3
}

func (a *zimArchive) ensureTOCPagesLocked() {
	if a.tocBuilt {
		return
	}
	a.tocBuilt = true
	if a.hdr.ArticleCount == 0 {
		return
	}
	f, err := os.Open(a.path)
	if err != nil {
		return
	}
	defer f.Close()

	n := int(a.hdr.ArticleCount)
	urlPtrs := make([]uint64, n)
	if _, err := f.Seek(int64(a.hdr.URLPtrPos), io.SeekStart); err != nil {
		return
	}
	if err := binary.Read(bufio.NewReaderSize(f, 128*1024), binary.LittleEndian, urlPtrs); err != nil {
		return
	}
	sort.Slice(urlPtrs, func(i, j int) bool { return urlPtrs[i] < urlPtrs[j] })

	wantNS := byte('C')
	if a.hdr.MajorVersion < 6 {
		wantNS = 'A'
	}

	type tocCandidate struct {
		clusterNum uint32
		blobNum    uint32
		ns         byte
		url        string
		title      string
		skip       bool
	}

	br := bufio.NewReaderSize(f, 512*1024)
	var curPos uint64 = ^uint64(0)
	var fixed [16]byte
	var candidates []tocCandidate
	clusterHTMLCount := make(map[uint32]int)
	clusterMaxBlob := make(map[uint32]uint32)

	for _, ptr := range urlPtrs {
		if curPos != ptr {
			if ptr > curPos && ptr-curPos <= 64*1024 {
				disc, derr := br.Discard(int(ptr - curPos))
				curPos += uint64(disc)
				if derr != nil || curPos != ptr {
					curPos = ^uint64(0)
				}
			}
			if curPos != ptr {
				if _, err := f.Seek(int64(ptr), io.SeekStart); err != nil {
					curPos = ^uint64(0)
					continue
				}
				br.Reset(f)
				curPos = ptr
			}
		}
		if _, err := io.ReadFull(br, fixed[:2]); err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += 2
		mimeID := binary.LittleEndian.Uint16(fixed[:2])
		if mimeID >= 0xfffd {
			continue
		}
		if _, err := io.ReadFull(br, fixed[2:16]); err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += 14
		ns := fixed[3]
		clusterNum := binary.LittleEndian.Uint32(fixed[8:12])
		blobNum := binary.LittleEndian.Uint32(fixed[12:16])

		uBytes, err := br.ReadBytes(0)
		if err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += uint64(len(uBytes))
		tBytes, err := br.ReadBytes(0)
		if err != nil {
			curPos = ^uint64(0)
			continue
		}
		curPos += uint64(len(tBytes))

		if ns != wantNS || int(mimeID) >= len(a.mimes) || !strings.HasPrefix(strings.ToLower(a.mimes[mimeID]), "text/html") {
			continue
		}
		uStr := string(bytes.TrimSuffix(uBytes, []byte{0}))
		tStr := string(bytes.TrimSuffix(tBytes, []byte{0}))
		if isNonMainTOCEntry(uStr, tStr) {
			continue
		}
		candidates = append(candidates, tocCandidate{
			clusterNum: clusterNum,
			blobNum:    blobNum,
			ns:         ns,
			url:        uStr,
			title:      tStr,
		})
		clusterHTMLCount[clusterNum]++
		if blobNum > clusterMaxBlob[clusterNum] {
			clusterMaxBlob[clusterNum] = blobNum
		}
	}

	if len(candidates) == 0 {
		return
	}

	// Inspect clusters that may contain HTML <meta http-equiv="refresh"> redirect stubs.
	// In small archives (<= 2000 HTML entries) we inspect all HTML clusters; in large archives
	// (like Wikipedia/Wikibooks), libzim packs ~220-byte redirect stubs into high-density clusters.
	inspectAll := len(candidates) <= 2000 || a.hdr.ClusterCount <= 16
	byCluster := make(map[uint32][]int)
	for idx := range candidates {
		c := candidates[idx].clusterNum
		if inspectAll || clusterMaxBlob[c] >= 200 || clusterHTMLCount[c] >= 150 || c+4 >= a.hdr.ClusterCount {
			byCluster[c] = append(byCluster[c], idx)
		}
	}
	for c, idxs := range byCluster {
		blobs, berr := a.loadClusterBlobs(f, c, false)
		if berr != nil {
			continue
		}
		for _, idx := range idxs {
			bNum := int(candidates[idx].blobNum)
			if bNum < 0 || bNum >= len(blobs) || isMetaRefreshRedirectBlob(blobs[bNum]) {
				candidates[idx].skip = true
			}
		}
	}

	frontEntry, hasFront := a.resolveFrontPageEntry(f)
	frontNormURL := ""
	if hasFront {
		frontNormURL = strings.TrimSuffix(strings.TrimSuffix(frontEntry.url, "index.html"), "/")
	}
	titleFreq := make(map[string]int)
	for i := range candidates {
		if candidates[i].skip {
			continue
		}
		t := strings.ToLower(strings.TrimSpace(candidates[i].title))
		if t != "" {
			titleFreq[t]++
		}
	}

	pages := make([]zimTitleRecord, 0, len(candidates))
	seenURL := make(map[string]bool, len(candidates))
	for i := range candidates {
		c := candidates[i]
		if c.skip || seenURL[c.url] {
			continue
		}
		isFront := hasFront && c.url == frontEntry.url
		if !isFront && hasFront {
			normC := strings.TrimSuffix(strings.TrimSuffix(c.url, "index.html"), "/")
			if normC == frontNormURL && (strings.HasSuffix(strings.ToLower(c.url), "/index.html") || strings.HasSuffix(c.url, "/")) {
				continue
			}
		}
		seenURL[c.url] = true
		title := strings.TrimSpace(c.title)
		if title == "" && !isWebFileOrGutenbergURL(c.url) {
			title = strings.TrimSpace(strings.ReplaceAll(c.url, "_", " "))
		}
		if strings.HasPrefix(title, "PHP: ") && strings.HasSuffix(title, " - Manual") {
			title = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(title, "PHP: "), " - Manual"))
		}
		lowT := strings.ToLower(title)
		badGenericTitle := title == "" ||
			(title == c.url && isWebFileOrGutenbergURL(c.url)) ||
			strings.HasSuffix(lowT, ".html") ||
			strings.HasSuffix(lowT, ".htm") ||
			strings.HasSuffix(lowT, ".php") ||
			(titleFreq[lowT] > 1 && isSiteWideTitle(a.stem, title))

		if isFront && (badGenericTitle || lowT == "index" || lowT == "main_page" || lowT == "main page") {
			title = "Main Page"
		} else if badGenericTitle {
			title = humanizeZIMURLTitle(c.url)
		} else {
			uSpaces := strings.ReplaceAll(c.url, "_", " ")
			if strings.Contains(c.url, "/") && !isWebFileOrGutenbergURL(c.url) && strings.HasSuffix(uSpaces, "/"+title) {
				title = uSpaces
			} else if strings.Contains(title, "_") && !strings.Contains(title, " ") && !strings.HasPrefix(title, "_") {
				title = strings.TrimSpace(strings.ReplaceAll(title, "_", " "))
			}
		}
		pages = append(pages, zimTitleRecord{
			ns:    c.ns,
			url:   c.url,
			title: title,
		})
	}

	frontURL := ""
	if hasFront {
		frontURL = frontEntry.url
	}
	sort.Slice(pages, func(i, j int) bool {
		fi := frontURL != "" && pages[i].url == frontURL
		fj := frontURL != "" && pages[j].url == frontURL
		ci := tocSortCategory(pages[i].title, fi)
		cj := tocSortCategory(pages[j].title, fj)
		if ci != cj {
			return ci < cj
		}
		ti := strings.ToLower(pages[i].title)
		tj := strings.ToLower(pages[j].title)
		if ti != tj {
			return ti < tj
		}
		return pages[i].url < pages[j].url
	})
	a.tocPages = pages
}

// listPages returns a paginated slice of visitable main HTML pages in the archive (excluding redirects and assets).
func (a *zimArchive) listPages(offset, limit int, filter string) ([]zimTitleRecord, int, bool) {
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	filter = strings.TrimSpace(filter)

	a.mu.Lock()
	a.ensureTOCPagesLocked()
	toc := a.tocPages
	a.mu.Unlock()

	if filter != "" {
		q := strings.ToLower(filter)
		terms := strings.Fields(q)
		hits := rankZIMTitleMatches(toc, q, terms, offset+limit+1)
		total := len(hits)
		hasMore := total > offset+limit
		if offset >= total {
			return nil, total, false
		}
		end := offset + limit
		if end > total {
			end = total
		}
		return hits[offset:end], total, hasMore
	}

	total := len(toc)
	if offset >= total {
		return nil, total, false
	}
	end := offset + limit
	hasMore := end < total
	if end > total {
		end = total
	}
	return toc[offset:end], total, hasMore
}

func (a *zimArchive) resolveFrontPageEntry(f *os.File) (zimResolvedEntry, bool) {
	if a.hdr.ArticleCount == 0 {
		return zimResolvedEntry{}, false
	}
	if a.hdr.MainPage != 0xffffffff && a.hdr.MainPage < a.hdr.ArticleCount {
		if entry, err := a.readEntryAt(f, a.hdr.MainPage); err == nil {
			if resolved, rerr := a.followRedirects(f, entry); rerr == nil && resolved.mimeID < 0xfffd {
				return resolved, true
			}
		}
	}
	for _, cand := range []string{"mainPage", "W/mainPage", "Main_Page", "index", "index.html", "index.htm", "Home", "Welcome"} {
		if entry, ok := a.findEntryFlex(f, cand); ok {
			if resolved, rerr := a.followRedirects(f, entry); rerr == nil && resolved.mimeID < 0xfffd {
				return resolved, true
			}
		}
	}
	limit := a.hdr.ArticleCount
	if limit > 64 {
		limit = 64
	}
	for idx := uint32(0); idx < limit; idx++ {
		e, err := a.readEntryAt(f, idx)
		if err != nil {
			continue
		}
		if e.mimeID == 0xffff {
			if resolved, rerr := a.followRedirects(f, e); rerr == nil {
				e = resolved
			}
		}
		if e.mimeID < 0xfffd && (e.ns == 'C' || e.ns == 'A') && int(e.mimeID) < len(a.mimes) {
			if strings.HasPrefix(strings.ToLower(a.mimes[e.mimeID]), "text/html") {
				return e, true
			}
		}
	}
	return zimResolvedEntry{}, false
}

func (a *zimArchive) findEntryFlex(f *os.File, subPath string) (zimResolvedEntry, bool) {
	_, e, ok := a.findEntryFlexWithIndex(f, subPath)
	return e, ok
}

func (a *zimArchive) findEntryFlexWithIndex(f *os.File, subPath string) (int, zimResolvedEntry, bool) {
	candidates := []string{subPath}
	if strings.Contains(subPath, " ") {
		candidates = append(candidates, strings.ReplaceAll(subPath, " ", "_"))
	}
	for _, cand := range candidates {
		cand = strings.TrimPrefix(cand, "/")
		if len(cand) >= 2 && cand[1] == '/' {
			ns := cand[0]
			rest := cand[2:]
			if idx, e, ok := a.findEntryWithIndex(f, ns, rest); ok {
				return idx, e, true
			}
			// ZIM v6 places -/... and I/... under namespace 'C'
			if idx, e, ok := a.findEntryWithIndex(f, 'C', cand); ok {
				return idx, e, true
			}
		}
		for _, tryNS := range []byte{'C', 'A', '-', 'I', 'W'} {
			if idx, e, ok := a.findEntryWithIndex(f, tryNS, cand); ok {
				return idx, e, true
			}
		}
	}
	return -1, zimResolvedEntry{}, false
}

// resolveZIMArticleURL verifies whether stemHint/articleHint resolves to a real entry
// inside local ZIM archives and returns the canonical /read/zim/<stem>/<ns>/<url> path.
func (s *Server) resolveZIMArticleURL(stemHint, articleHint string) (string, bool) {
	if s.dataDir == "" || strings.TrimSpace(articleHint) == "" {
		return "", false
	}
	stems := s.listLocalZIMStems()
	if len(stems) == 0 {
		return "", false
	}

	var tryStems []string
	if stemHint != "" {
		cleanStem := filepath.Base(stemHint)
		for _, st := range stems {
			if strings.EqualFold(st, cleanStem) {
				tryStems = append(tryStems, st)
				break
			}
		}
	}
	if len(tryStems) == 0 {
		tryStems = stems
	}

	subPath, frag, hasFrag := strings.Cut(articleHint, "#")
	if unesc, err := url.PathUnescape(subPath); err == nil {
		subPath = unesc
	}
	subPath = strings.TrimPrefix(subPath, "/")

	for _, st := range tryStems {
		zimPath := filepath.Join(s.dataDir, "zim", st+".zim")
		arc, err := getZIMArchive(zimPath, st)
		if err != nil {
			continue
		}
		f, err := os.Open(arc.path)
		if err != nil {
			continue
		}
		arc.mu.Lock()
		entry, found := arc.findEntryFlex(f, subPath)
		if found && entry.mimeID == 0xffff {
			if redir, rerr := arc.followRedirects(f, entry); rerr == nil {
				entry = redir
			}
		}
		arc.mu.Unlock()
		_ = f.Close()

		if found && entry.mimeID < 0xfffd {
			targetPath, targetFrag, tHasFrag := strings.Cut(entry.url, "#")
			resolved := fmt.Sprintf("/read/zim/%s/%c/%s", url.PathEscape(st), entry.ns, targetPath)
			if tHasFrag && targetFrag != "" {
				resolved += "#" + targetFrag
			} else if hasFrag && frag != "" {
				resolved += "#" + frag
			}
			return resolved, true
		}
	}
	return "", false
}

// readZIMArticlePlainText reads a specific article's cleaned plain text directly from a local ZIM file.
func (s *Server) readZIMArticlePlainText(stemHint, articleHint string, maxRunes int) (title, plain string, resolvedPath string, ok bool) {
	if s.dataDir == "" || strings.TrimSpace(stemHint) == "" || strings.TrimSpace(articleHint) == "" {
		return "", "", "", false
	}
	resolved, rok := s.resolveZIMArticleURL(stemHint, articleHint)
	if !rok {
		return "", "", "", false
	}
	// resolved has form /read/zim/<stem>/<subPath>
	cleanPath, _, _ := strings.Cut(resolved, "?")
	cleanPath = strings.TrimPrefix(cleanPath, "/read/zim/")
	slash := strings.IndexByte(cleanPath, '/')
	if slash <= 0 {
		return "", "", "", false
	}
	stem := filepath.Base(cleanPath[:slash])
	if u, err := url.PathUnescape(stem); err == nil {
		stem = u
	}
	subPath := cleanPath[slash+1:]
	if u, err := url.PathUnescape(subPath); err == nil {
		subPath = u
	}
	zimPath := filepath.Join(s.dataDir, "zim", stem+".zim")
	arc, err := getZIMArchive(zimPath, stem)
	if err != nil {
		return "", "", "", false
	}
	f, err := os.Open(arc.path)
	if err != nil {
		return "", "", "", false
	}
	defer f.Close()

	arc.mu.Lock()
	entry, found := arc.findEntryFlex(f, subPath)
	if found && entry.mimeID == 0xffff {
		if redir, rerr := arc.followRedirects(f, entry); rerr == nil {
			entry = redir
		}
	}
	var blob []byte
	if found && entry.mimeID < 0xfffd {
		blob, _ = arc.readBlob(f, entry.clusterNum, entry.blobNum)
	}
	arc.mu.Unlock()
	if !found || len(blob) == 0 {
		return "", "", "", false
	}
	t, txt := ai.HTMLToPlainText(string(blob), entry.title, maxRunes)
	if t == "" {
		t = subPath
	}
	return t, txt, resolved, strings.TrimSpace(txt) != ""
}

func (s *Server) listLocalZIMStems() []string {
	if s.dataDir == "" {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(s.dataDir, "zim"))
	if err != nil {
		return nil
	}
	var stems []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".zim") {
			stems = append(stems, strings.TrimSuffix(e.Name(), filepath.Ext(e.Name())))
		}
	}
	sort.Strings(stems)
	return stems
}

func (s *Server) hasLocalZIMFiles() bool {
	return len(s.listLocalZIMStems()) > 0
}

func (s *Server) isZIMIndexed(zimPath string) bool {
	if s.db == nil {
		return false
	}
	cleanP := filepath.Clean(zimPath)
	slashP := filepath.ToSlash(cleanP)
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM rag_documents WHERE source_path IN (?, ?, ?) LIMIT 1`, zimPath, cleanP, slashP).Scan(&one)
	return err == nil && one == 1
}
