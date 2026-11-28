package store

// torrent.pb.go is generated from torrent.proto and committed, so building the
// scanner needs neither protoc nor the plugin. To regenerate it, install
// protoc and run `go generate ./store`; the plugin version is pinned by the
// tool directive in go.mod.
//go:generate sh -c "protoc --plugin=protoc-gen-go=$(go tool -n protoc-gen-go) --go_out=. --go_opt=paths=source_relative torrent.proto"
