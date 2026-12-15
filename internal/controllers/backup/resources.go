package backup

import (
	"encoding/json"

	"github.com/cristiansteib/hearthctl/internal/columns"
	"github.com/cristiansteib/hearthctl/internal/resources"
)

// KindBackup is one backup set.
const KindBackup = "Backup"

const backupTemplate = `apiVersion: hearthctl/v1
kind: Backup
metadata:
  # lowercase letters, digits and '-'; snapshots are named <name>-<UTC time>.tar.gz.age
  name: etc
spec:
  paths: [/etc/hearthctl]
  exclude: ["*.tmp"]
  schedule:
    interval: 24h
    # at: "03:30"   # daily at this local time instead
  destination:
    # Exactly one of:
    local:
      path: /var/lib/hearthctl/backups   # or a mount; the daemon needs write access
    # s3:
    #   endpoint: https://<account>.r2.cloudflarestorage.com   # empty: AWS
    #   region: auto
    #   bucket: my-backups
    #   prefix: raspberrypi
    #   accessKeyID: <key id>
    #   secretAccessKeySecretRef: s3-backup   # hearthctl auth secret s3-backup
    # gdrive:
    #   folder: hearthctl-backups
    #   credentialsSecretRef: gdrive          # hearthctl auth gdrive
  encryption:
    # age public keys. Make one elsewhere (age-keygen -o key.txt) and keep
    # key.txt off this host: it is the only way to read the backups.
    recipients: [age1...]
  retention:
    keepDaily: 7
    keepWeekly: 4
    keepMonthly: 6
`

func init() {
	resources.RegisterKind(resources.Kind{
		Name: KindBackup, Plural: "backups", ShortNames: []string{"bk"},
		Description: "An encrypted, scheduled backup of local paths, with retention",
		Creatable:   true, Deletable: true,
		DeleteNote: "Stops making this backup; existing snapshots stay where they are.",
		Template:   func() string { return backupTemplate },
		Columns: []resources.Column{
			{Name: "Name", MinWidth: 10, JSONPath: ".metadata.name"},
			{Name: "Status", MinWidth: 9, Expression: `has(self.status) ? self.status.phase : "Unknown"`,
				Health: `value == "Succeeded" ? "ok" : value == "Failed" ? "bad" : value in ["Pending", "Unknown"] ? "info" : "warn"`},
			{Name: "Last", Priority: 1, MinWidth: 4, Type: columns.TypeDate, Description: "Last successful backup",
				JSONPath: ".status.lastSuccess"},
			{Name: "Size", Priority: 1, MinWidth: 5, Type: columns.TypeInteger, Format: columns.FormatBytes,
				Description: "Size of the last snapshot (compressed, encrypted)", JSONPath: ".status.lastRun.bytes"},
			{Name: "Snapshots", Priority: 2, Type: columns.TypeInteger, JSONPath: ".status.snapshots"},
			{Name: "Next", Priority: 2, MinWidth: 4, Description: "Time until the next run",
				Expression: `has(self.status.nextRun) ? age(self.status.nextRun) : ""`},
			{Name: "Destination", Priority: 3, MinWidth: 12, JSONPath: ".status.destination"},
			{Name: "Message", Priority: 1, MinWidth: 20, JSONPath: ".status.lastRun.error"},
		},
	}, resources.NamedList[BackupSpec]{
		Kind: KindBackup, Controller: Name, Key: "backups",
		Defaults: func() any { return DefaultSpec() },
		Check:    func(_ string, s BackupSpec) error { return s.Validate() },
		Status: func(name string, d json.RawMessage) any {
			return resources.DetailsEntry(d, "backups", name)
		},
	})
}
