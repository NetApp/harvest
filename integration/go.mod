module github.com/Netapp/harvest-automation

go 1.27

replace github.com/netapp/harvest/v2 => ../

require (
	github.com/carlmjohnson/requests/v2 v2.26.0
	github.com/netapp/harvest/v2 v2.0.0-20260810113142-174afaf73702
	golang.org/x/text v0.44.0
)

require (
	github.com/goccy/go-yaml v1.19.2 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	github.com/spf13/cobra v1.10.2 // indirect
	github.com/spf13/pflag v1.1.0 // indirect
	golang.org/x/net v0.63.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	gopkg.in/natefinch/lumberjack.v2 v2.2.1 // indirect
)
