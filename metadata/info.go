package metadata

import (
	"errors"
	"sort"
	"strings"

	"dht-scanner/bencode"
)

// File is one file of a torrent.
type File struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// Info is the part of an info dictionary the crawler reports.
type Info struct {
	Name      string
	Files     []File
	TotalSize int64
}

// ParseInfo extracts the name and file list from a raw info dictionary. It
// understands single-file and multi-file v1 torrents and the v2 "file tree".
func ParseInfo(raw []byte) (*Info, error) {
	d, _, err := bencode.DecodeDict(raw)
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
			parts, ok := fd["path.utf-8"].([]any)
			if !ok {
				parts, _ = fd["path"].([]any)
			}
			size, _ := bencode.Int(fd, "length")
			info.Files = append(info.Files, File{Path: joinPath(parts), Size: size})
		}
	} else if size, ok := bencode.Int(d, "length"); ok {
		info.Files = []File{{Path: info.Name, Size: size}}
	} else if tree := bencode.Sub(d, "file tree"); tree != nil {
		walkTree(tree, "", &info.Files)
	} else {
		return nil, errors.New("info dictionary lists no files")
	}

	for _, f := range info.Files {
		info.TotalSize += f.Size
	}
	return info, nil
}

// walkTree flattens a BEP 52 file tree. A file is a dictionary whose "" key
// holds its properties; anything else is a directory.
func walkTree(tree bencode.Dict, prefix string, files *[]File) {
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
		path := prefix + clean(name)
		if props, ok := child[""].(bencode.Dict); ok {
			size, _ := bencode.Int(props, "length")
			*files = append(*files, File{Path: path, Size: size})
			continue
		}
		walkTree(child, path+"/", files)
	}
}

func joinPath(parts []any) string {
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		if s, ok := p.(string); ok {
			names = append(names, clean(s))
		}
	}
	return strings.Join(names, "/")
}

// clean makes a peer-supplied name safe to emit as JSON text.
func clean(s string) string {
	return strings.ToValidUTF8(s, "\uFFFD")
}
