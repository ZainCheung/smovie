module smovie

go 1.27.3

require (
	github.com/beilunyang/openhongguo v0.4.1
	github.com/egoist/mygo v0.7.4
)

require (
	github.com/ebitengine/purego v0.11.1 // indirect
	github.com/go-text/typesetting v0.3.5 // indirect
	golang.org/x/image v0.46.0 // indirect
	golang.org/x/net v0.59.0 // indirect
	golang.org/x/text v0.43.0 // indirect
)

// Temporary replace carrying upstream PR #30 (zeroed device risk flags & x-medusa on playback)
// until beilunyang/openhongguo releases v0.4.2.
replace github.com/beilunyang/openhongguo => github.com/hoangnecon/openhongguo v0.4.2-0.20261216201726-730b6c37b0e1
