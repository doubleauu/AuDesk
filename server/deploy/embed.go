package deploy

import _ "embed"

//go:embed deploy-vps.sh
var Script []byte
