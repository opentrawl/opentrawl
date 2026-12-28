module github.com/opentrawl/opentrawl/plugins/trawl-intervals

go 1.26.4

require github.com/opentrawl/opentrawl/trawlkit v0.13.1

require (
	github.com/mattn/go-sqlite3 v1.14.47 // indirect
	github.com/pelletier/go-toml/v2 v2.4.2 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	golang.org/x/sys v0.46.0 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)

replace github.com/opentrawl/opentrawl/trawlkit => ../../trawlkit
