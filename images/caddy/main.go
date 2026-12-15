// Caddy as the deployment runs it: the official release with the standard modules, built
// here so its Go toolchain and dependency fixes need not wait for an upstream rebuild.
package main

import (
	caddycmd "github.com/caddyserver/caddy/v2/cmd"

	_ "github.com/caddyserver/caddy/v2/modules/standard"
)

func main() {
	caddycmd.Main()
}
