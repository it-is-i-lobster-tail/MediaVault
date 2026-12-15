// This empty module keeps the Go tool out of the web app (webApp/client/), in
// particular webApp/client/node_modules, where npm packages may ship .go files
// (go vet ./..., go test ./..., gopls). The console has no Go code here;
// its Go side is webApp/server and audio/cmd/neptone-console.
module neptone/console-web-ignored

go 1.27
