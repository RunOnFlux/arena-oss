// The docs site's generator, a module of its own: a studio that requires arena-oss gets neither it nor its libraries
// (arena plan P2.10 D46).
module github.com/runonflux/arena-oss/tools/site

go 1.27.0

toolchain go1.27.4

require (
	github.com/alecthomas/chroma/v2 v2.27.0
	github.com/runonflux/arena-oss v0.0.0
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3
	github.com/yuin/goldmark v1.8.8
	go.yaml.in/yaml/v3 v3.0.6
	golang.org/x/net v0.63.0
)

require (
	github.com/dlclark/regexp2/v2 v2.2.1 // indirect
	golang.org/x/text v0.44.0 // indirect
)

replace github.com/runonflux/arena-oss => ../..
