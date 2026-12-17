// This empty module keeps the Go tool out of the web app (webApp/client/), in
// particular webApp/client/node_modules, where npm packages may ship .go files
// (go vet ./..., go test ./..., gopls). The console has no Go code here;
// it has no Go side until the admin console is rebuilt.
module neptone/console-web-ignored

go 1.27
