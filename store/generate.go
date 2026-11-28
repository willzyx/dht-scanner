package store

// torrent.pb.go is generated from torrent.proto and is not committed: before
// the first build, and after the .proto changes, install protoc and run
// `go generate ./store`. The plugin version is pinned by the tool directive in
// go.mod. The Docker image generates the file itself.
//go:generate sh -c "protoc --plugin=protoc-gen-go=$(go tool -n protoc-gen-go) --go_out=. --go_opt=paths=source_relative torrent.proto"
