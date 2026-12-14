// zim_format.go handles the low-level binary ZIM v5/v6 archive format:
// parsing headers, reading directory entries, following redirects, decompressing
// zstd/XZ/uncompressed clusters with a bounded LRU cache, and reading metadata/icons.
// Search & TOC live in zim_search.go; the HTTP article viewer lives in zim_reader.go.
package web

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"ark/internal/ai"

	"github.com/klauspost/compress/zstd"
)

type cachedZIMCluster struct {
	id    uint32
	blobs [][]byte
}

type zimTitleRecord struct {
	ns    byte
	url   string
	title string
}

type zimArchive struct {
	mu              sync.Mutex
	path            string
	stem            string
	size            int64
	modUnixNano     int64
	hdr             ai.ZIMHeader
	mimes           []string
	dataEnd         uint64
	zstdDec         *zstd.Decoder
	clusters        []cachedZIMCluster
	titles          []zimTitleRecord
	titlesBuilt     bool
	flatTitles      []byte
	flatTitleFile   string
	flatTitleNS     byte
	flatTitlesBuilt bool
	flatTitlesSkip  bool
	flatTitleUsedAt time.Time
	tocPages        []zimTitleRecord
	tocBuilt        bool
	metaLoaded      bool
	metaTitle       string
	metaDesc        string
}

var (
	zimCacheMu sync.Mutex
	zimCache   = make(map[string]*zimArchive)
)

func getZIMArchive(filePath, stem string) (*zimArchive, error) {
	st, err := os.Stat(filePath)
	if err != nil {
		return nil, err
	}

	zimCacheMu.Lock()
	existing := zimCache[filePath]
	if existing != nil && existing.size == st.Size() && existing.modUnixNano == st.ModTime().UnixNano() {
		zimCacheMu.Unlock()
		return existing, nil
	}
	if existing != nil {
		existing.close()
		delete(zimCache, filePath)
	}
	zimCacheMu.Unlock()

	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	hdr, err := ai.ReadZIMHeader(f)
	if err != nil {
		return nil, err
	}

	if _, err := f.Seek(int64(hdr.MimeListPos), io.SeekStart); err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(f, 8192)
	var mimes []string
	for len(mimes) < 1024 {
		s, err := br.ReadString(0)
		if err != nil {
			return nil, fmt.Errorf("read zim mimes: %w", err)
		}
		mt := strings.TrimSuffix(s, "\x00")
		if mt == "" {
			break
		}
		mimes = append(mimes, mt)
	}

	zdec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}

	dataEnd := uint64(st.Size())
	if hdr.ChecksumPos > hdr.ClusterPtrPos && hdr.ChecksumPos < dataEnd {
		dataEnd = hdr.ChecksumPos
	}

	arc := &zimArchive{
		path:        filePath,
		stem:        stem,
		size:        st.Size(),
		modUnixNano: st.ModTime().UnixNano(),
		hdr:         hdr,
		mimes:       mimes,
		dataEnd:     dataEnd,
		zstdDec:     zdec,
	}

	zimCacheMu.Lock()
	if existing, ok := zimCache[filePath]; ok && existing.size == st.Size() && existing.modUnixNano == st.ModTime().UnixNano() {
		zimCacheMu.Unlock()
		arc.close()
		return existing, nil
	}
	if old, ok := zimCache[filePath]; ok {
		old.close()
	}
	zimCache[filePath] = arc
	zimCacheMu.Unlock()
	return arc, nil
}

func (a *zimArchive) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.zstdDec != nil {
		a.zstdDec.Close()
		a.zstdDec = nil
	}
}

type zimResolvedEntry struct {
	mimeID      uint16
	ns          byte
	clusterNum  uint32
	blobNum     uint32
	redirectIdx uint32
	url         string
	title       string
}

func (a *zimArchive) readEntryAt(f *os.File, idx uint32) (zimResolvedEntry, error) {
	if idx >= a.hdr.ArticleCount {
		return zimResolvedEntry{}, fmt.Errorf("entry index out of range")
	}
	var ptrBuf [8]byte
	if _, err := f.ReadAt(ptrBuf[:], int64(a.hdr.URLPtrPos)+int64(idx)*8); err != nil {
		return zimResolvedEntry{}, err
	}
	pos := binary.LittleEndian.Uint64(ptrBuf[:])
	return a.readEntryAtOffset(f, pos)
}

func (a *zimArchive) readEntryAtOffset(f *os.File, pos uint64) (zimResolvedEntry, error) {
	var buf [512]byte
	n, err := f.ReadAt(buf[:], int64(pos))
	if err != nil && !errors.Is(err, io.EOF) && n < 12 {
		return zimResolvedEntry{}, err
	}
	raw := buf[:n]
	if len(raw) < 12 {
		return zimResolvedEntry{}, fmt.Errorf("short entry")
	}
	mimeID := binary.LittleEndian.Uint16(raw[0:2])
	ns := raw[3]
	var e zimResolvedEntry
	e.mimeID = mimeID
	e.ns = ns

	var strStart int
	if mimeID == 0xffff {
		e.redirectIdx = binary.LittleEndian.Uint32(raw[8:12])
		strStart = 12
	} else if mimeID >= 0xfffd {
		strStart = 8
	} else {
		if len(raw) < 16 {
			return zimResolvedEntry{}, fmt.Errorf("short content entry")
		}
		e.clusterNum = binary.LittleEndian.Uint32(raw[8:12])
		e.blobNum = binary.LittleEndian.Uint32(raw[12:16])
		strStart = 16
	}

	if strStart < len(raw) {
		rest := raw[strStart:]
		if z1 := bytes.IndexByte(rest, 0); z1 >= 0 {
			e.url = string(rest[:z1])
			rest2 := rest[z1+1:]
			if z2 := bytes.IndexByte(rest2, 0); z2 >= 0 {
				e.title = string(rest2[:z2])
			} else {
				e.title = string(rest2)
			}
		}
	}
	if e.title == "" {
		e.title = e.url
	}
	return e, nil
}

func (a *zimArchive) findEntry(f *os.File, ns byte, urlPath string) (zimResolvedEntry, bool) {
	_, e, ok := a.findEntryWithIndex(f, ns, urlPath)
	return e, ok
}

func (a *zimArchive) findEntryWithIndex(f *os.File, ns byte, urlPath string) (int, zimResolvedEntry, bool) {
	if a.hdr.ArticleCount == 0 {
		return -1, zimResolvedEntry{}, false
	}
	n := int(a.hdr.ArticleCount)
	idx := sort.Search(n, func(i int) bool {
		e, err := a.readEntryAt(f, uint32(i))
		if err != nil {
			return false
		}
		if e.ns != ns {
			return e.ns > ns
		}
		return e.url >= urlPath
	})
	if idx >= n {
		return -1, zimResolvedEntry{}, false
	}
	e, err := a.readEntryAt(f, uint32(idx))
	if err != nil || e.ns != ns || e.url != urlPath {
		return -1, zimResolvedEntry{}, false
	}
	return idx, e, true
}

func (a *zimArchive) adjacentHTMLPages(f *os.File, idx int, ns byte) (prev *zimTitleRecord, next *zimTitleRecord) {
	if idx < 0 || uint32(idx) >= a.hdr.ArticleCount {
		return nil, nil
	}
	const maxScan = 25000
	for i := idx - 1; i >= 0 && idx-i <= maxScan; i-- {
		e, err := a.readEntryAt(f, uint32(i))
		if err != nil {
			continue
		}
		if e.ns != ns {
			break
		}
		if e.mimeID < 0xfffd && int(e.mimeID) < len(a.mimes) && strings.HasPrefix(strings.ToLower(a.mimes[e.mimeID]), "text/html") {
			prev = &zimTitleRecord{ns: e.ns, url: e.url, title: e.title}
			break
		}
	}
	n := int(a.hdr.ArticleCount)
	for i := idx + 1; i < n && i-idx <= maxScan; i++ {
		e, err := a.readEntryAt(f, uint32(i))
		if err != nil {
			continue
		}
		if e.ns != ns {
			break
		}
		if e.mimeID < 0xfffd && int(e.mimeID) < len(a.mimes) && strings.HasPrefix(strings.ToLower(a.mimes[e.mimeID]), "text/html") {
			next = &zimTitleRecord{ns: e.ns, url: e.url, title: e.title}
			break
		}
	}
	return prev, next
}

func (a *zimArchive) followRedirects(f *os.File, e zimResolvedEntry) (zimResolvedEntry, error) {
	for hop := 0; hop < 8 && e.mimeID == 0xffff; hop++ {
		next, err := a.readEntryAt(f, e.redirectIdx)
		if err != nil {
			return e, err
		}
		e = next
	}
	return e, nil
}

func (a *zimArchive) loadClusterBlobs(f *os.File, clusterNum uint32, cache bool) ([][]byte, error) {
	for i := range a.clusters {
		if a.clusters[i].id == clusterNum {
			return a.clusters[i].blobs, nil
		}
	}
	if clusterNum >= a.hdr.ClusterCount {
		return nil, fmt.Errorf("cluster %d out of range", clusterNum)
	}

	var pair [16]byte
	if _, err := f.ReadAt(pair[:8], int64(a.hdr.ClusterPtrPos)+int64(clusterNum)*8); err != nil {
		return nil, err
	}
	startPos := binary.LittleEndian.Uint64(pair[:8])
	endPos := a.dataEnd
	if clusterNum+1 < a.hdr.ClusterCount {
		if _, err := f.ReadAt(pair[8:16], int64(a.hdr.ClusterPtrPos)+int64(clusterNum+1)*8); err == nil {
			next := binary.LittleEndian.Uint64(pair[8:16])
			if next > startPos {
				endPos = next
			}
		}
	}
	const maxRead = 64 * 1024 * 1024
	if endPos <= startPos || endPos-startPos > maxRead {
		return nil, fmt.Errorf("invalid cluster bounds")
	}

	raw := make([]byte, endPos-startPos)
	if _, err := f.ReadAt(raw, int64(startPos)); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	blobs, err := ai.ParseZIMCluster(raw, a.zstdDec)
	if err != nil {
		return nil, err
	}

	if cache {
		if len(a.clusters) >= 8 {
			a.clusters = append(a.clusters[1:], cachedZIMCluster{id: clusterNum, blobs: blobs})
		} else {
			a.clusters = append(a.clusters, cachedZIMCluster{id: clusterNum, blobs: blobs})
		}
	}
	return blobs, nil
}

func (a *zimArchive) readBlob(f *os.File, clusterNum, blobNum uint32) ([]byte, error) {
	blobs, err := a.loadClusterBlobs(f, clusterNum, true)
	if err != nil {
		return nil, err
	}
	if int(blobNum) >= len(blobs) {
		return nil, fmt.Errorf("blob index %d out of range", blobNum)
	}
	return blobs[blobNum], nil
}

func (a *zimArchive) readTitleEntryIdx(f *os.File, titlePosIdx uint32) (uint32, error) {
	if titlePosIdx >= a.hdr.ArticleCount || a.hdr.TitlePtrPos == 0 {
		return 0, fmt.Errorf("title index out of range")
	}
	var buf [4]byte
	if _, err := f.ReadAt(buf[:], int64(a.hdr.TitlePtrPos)+int64(titlePosIdx)*4); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(buf[:]), nil
}

func (a *zimArchive) readMetaEntryBytes(f *os.File, key string) ([]byte, string) {
	e, ok := a.findEntry(f, 'M', key)
	if !ok {
		return nil, ""
	}
	if e.mimeID == 0xffff {
		t, rerr := a.followRedirects(f, e)
		if rerr != nil {
			return nil, ""
		}
		e = t
	}
	if e.mimeID >= 0xfffd {
		return nil, ""
	}
	blob, err := a.readBlob(f, e.clusterNum, e.blobNum)
	if err != nil || len(blob) == 0 {
		return nil, ""
	}
	mt := ""
	if int(e.mimeID) < len(a.mimes) {
		mt = a.mimes[e.mimeID]
	}
	return blob, mt
}

func (a *zimArchive) metadata() (title, desc string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.metaLoaded {
		return a.metaTitle, a.metaDesc
	}
	a.metaLoaded = true
	if f, err := os.Open(a.path); err == nil {
		defer f.Close()
		if raw, _ := a.readMetaEntryBytes(f, "Title"); len(raw) > 0 {
			a.metaTitle = strings.TrimSpace(string(raw))
		}
		if raw, _ := a.readMetaEntryBytes(f, "Description"); len(raw) > 0 {
			a.metaDesc = strings.TrimSpace(string(raw))
		}
	}
	return a.metaTitle, a.metaDesc
}

func (a *zimArchive) embeddedIcon() ([]byte, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f, err := os.Open(a.path)
	if err != nil {
		return nil, ""
	}
	defer f.Close()
	for _, key := range []string{"Illustration_48x48@1", "Illustration_96x96@1", "favicon"} {
		if raw, mt := a.readMetaEntryBytes(f, key); len(raw) > 0 {
			if mt == "" {
				mt = http.DetectContentType(raw)
			}
			return raw, mt
		}
	}
	return nil, ""
}

func (a *zimArchive) hasValidTitlePtr() bool {
	return a.hdr.TitlePtrPos > 0 && a.hdr.TitlePtrPos != ^uint64(0) && a.hdr.TitlePtrPos+uint64(a.hdr.ArticleCount)*4 <= uint64(a.size)
}
