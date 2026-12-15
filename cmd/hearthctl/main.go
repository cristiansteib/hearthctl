// Command hearthctl is the controller-manager daemon and its CLI.
package main

import (
	"os"

	"github.com/cristiansteib/hearthctl/internal/cli"
	_ "github.com/cristiansteib/hearthctl/internal/controllers/backup"
	_ "github.com/cristiansteib/hearthctl/internal/controllers/bot"        // registers the bot controller
	_ "github.com/cristiansteib/hearthctl/internal/controllers/ddns"       // registers the ddns controller
	_ "github.com/cristiansteib/hearthctl/internal/controllers/node"       // registers the node controller
	_ "github.com/cristiansteib/hearthctl/internal/controllers/notifier"   // registers the notifier controller
	_ "github.com/cristiansteib/hearthctl/internal/controllers/selfupdate" // registers the selfupdate controller
	"github.com/cristiansteib/hearthctl/internal/update"
)

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	update.CurrentVersion = version
	os.Exit(cli.Execute(version))
}
