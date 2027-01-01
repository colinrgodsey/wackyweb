module github.com/colinrgodsey/wackyweb

go 1.26.6

toolchain go1.26.12

require (
	github.com/colinrgodsey/wackypub v0.0.0-20261221184246-d8aed561694a
	google.golang.org/grpc v1.86.0
	google.golang.org/protobuf v1.36.12
)

require (
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260928230214-8a89bd6388cc // indirect
)

// Local until the waiting/started signal merges in wackypub (#212); host: replace with go get github.com/colinrgodsey/wackypub@<merged signal commit>.
replace github.com/colinrgodsey/wackypub => ../wackypub-queue-plan
