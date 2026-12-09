module github.com/mycroblog/plugin/plugins/my-billing-cloudflare

go 1.27.4

require (
	connectrpc.com/connect v1.21.1
	github.com/cloudflare/cloudflare-go/v7 v7.16.0
	github.com/mycroblog/plugin v0.0.0-00010101000000-000000000000
)

require (
	github.com/tidwall/gjson v1.14.4 // indirect
	github.com/tidwall/match v1.1.1 // indirect
	github.com/tidwall/pretty v1.2.1 // indirect
	github.com/tidwall/sjson v1.2.5 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

replace github.com/mycroblog/plugin => ../..
