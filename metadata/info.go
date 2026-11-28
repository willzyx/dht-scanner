package metadata

import (
	"errors"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"dht-scanner/bencode"
)

// An info dictionary is written by a stranger and is only known to match its
// hash, so everything taken from it is bounded.
const (
	// MaxFiles is how many files of a torrent are kept. Torrents with more
	// are still counted and sized in full.
	MaxFiles = 150
	// MaxNameLen is the longest torrent name or file path kept, in bytes;
	// longer ones are cut.
	MaxNameLen = 1024
	// maxInfoValues is the number of bencoded values an info dictionary may
	// hold, which leaves room for about a hundred thousand files. Past it the
	// torrent is refused: its files could not even be counted without
	// building all of them in memory.
	maxInfoValues = 500_000
)

// File is one file of a torrent.
type File struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// Info is the part of an info dictionary the crawler reports.
type Info struct {
	Name string
	// Files holds the first MaxFiles files. FileCount and TotalSize cover all
	// of them.
	Files     []File
	FileCount int
	TotalSize int64
}

// parsing lets one info dictionary be decoded at a time. Decoding is quick,
// while the decoded form of a hostile dictionary takes tens of megabytes:
// with every worker at it at once that would add up.
var parsing sync.Mutex

// ParseInfo extracts the name and file list from a raw info dictionary. It
// understands single-file and multi-file v1 torrents and the v2 "file tree".
func ParseInfo(raw []byte) (*Info, error) {
	parsing.Lock()
	defer parsing.Unlock()

	d, _, err := bencode.DecodeDictLimit(raw, maxInfoValues)
	if err != nil {
		return nil, err
	}
	name, ok := bencode.Str(d, "name.utf-8")
	if !ok {
		name, _ = bencode.Str(d, "name")
	}
	info := &Info{Name: clean(name)}

	if files, ok := d["files"].([]any); ok {
		for _, f := range files {
			fd, ok := f.(bencode.Dict)
			if !ok {
				continue
			}
			size, _ := bencode.Int(fd, "length")
			info.add(size, func() string {
				parts, ok := fd["path.utf-8"].([]any)
				if !ok {
					parts, _ = fd["path"].([]any)
				}
				return joinPath(parts)
			})
		}
	} else if size, ok := bencode.Int(d, "length"); ok {
		info.add(size, func() string { return info.Name })
	} else if tree := bencode.Sub(d, "file tree"); tree != nil {
		info.walkTree(tree, nil)
	} else {
		return nil, errors.New("info dictionary lists no files")
	}
	return info, nil
}

// add counts one file. Its path is asked for only if the file is one of those
// kept, so the files past MaxFiles cost nothing but the counting.
func (info *Info) add(size int64, path func() string) {
	// A negative size is nonsense, and a total that overflows would turn
	// into one.
	size = max(size, 0)
	if size > math.MaxInt64-info.TotalSize {
		info.TotalSize = math.MaxInt64
	} else {
		info.TotalSize += size
	}
	info.FileCount++
	if len(info.Files) < MaxFiles {
		info.Files = append(info.Files, File{Path: path(), Size: size})
	}
}

// walkTree flattens a BEP 52 file tree. A file is a dictionary whose "" key
// holds its properties; anything else is a directory. dirs are the names of
// the directories above tree.
func (info *Info) walkTree(tree bencode.Dict, dirs []string) {
	names := make([]string, 0, len(tree))
	for name := range tree {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		child, ok := tree[name].(bencode.Dict)
		if !ok {
			continue
		}
		// The slice is cut to its length first, so that appending never
		// writes into the array a sibling's path is still read from.
		path := append(dirs[:len(dirs):len(dirs)], name)
		if props, ok := child[""].(bencode.Dict); ok {
			size, _ := bencode.Int(props, "length")
			info.add(size, func() string { return clean(strings.Join(path, "/")) })
			continue
		}
		info.walkTree(child, path)
	}
}

func joinPath(parts []any) string {
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		if s, ok := p.(string); ok {
			names = append(names, s)
		}
	}
	return clean(strings.Join(names, "/"))
}

// clean makes a peer-supplied name safe to emit as JSON text and cuts it to
// MaxNameLen bytes, at a character boundary.
func clean(s string) string {
	// Cut generously first: the rest of an overlong name need not be
	// examined, let alone copied.
	if len(s) > MaxNameLen+utf8.UTFMax {
		s = s[:MaxNameLen+utf8.UTFMax]
	}
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= MaxNameLen {
		return s
	}
	n := MaxNameLen
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
