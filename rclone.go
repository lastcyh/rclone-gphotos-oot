// Sync files and directories to and from local and remote object stores
//
// Nick Craig-Wood <nick@craig-wood.com>
package main

import (
	_ "github.com/rclone/rclone/backend/combine" // combine原画/在线播目录
	_ "github.com/rclone/rclone/backend/local"   // local backend
	"github.com/rclone/rclone/cmd"
	_ "github.com/rclone/rclone/cmd/all"                         // import all commands
	_ "github.com/rclone/rclone/lib/plugin"                      // import plugins
	_ "github.com/user/rclone-gphotos-oot/backend/gphotosmobile" // your out of tree backend
)

func main() {
	cmd.Main()
}
