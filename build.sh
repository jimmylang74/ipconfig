
go build -o ipconfig .
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o ipconfig-linux-amd64 .
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o ipconfig-linux-arm64 .

