#!/bin/bash

set -e

export GO111MODULE="on"
CGO_ENABLED=1 go test -tags 's3 metadata' -v -race -coverprofile=coverage.txt -covermode=atomic -coverpkg github.com/aerokube/selenoid,github.com/aerokube/selenoid/session,github.com/aerokube/selenoid/config,github.com/aerokube/selenoid/protect,github.com/aerokube/selenoid/service,github.com/aerokube/selenoid/upload,github.com/aerokube/selenoid/info,github.com/aerokube/selenoid/jsonerror . ./service
CGO_ENABLED=1 go test -tags 's3 metadata' -v -race -coverprofile=coverage.txt -covermode=atomic -coverpkg github.com/aerokube/selenoid/wsdriver ./wsdriver

# Keep module advisories visible without treating unused Docker daemon code as a client vulnerability.
go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 -show verbose -tags 's3,metadata' ./...
