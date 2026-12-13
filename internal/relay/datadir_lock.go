package relay

import "errors"

// dataDirLockFile is the lock a running relay holds on its data dir.
const dataDirLockFile = "relay.lock"

// errDataDirInUse: another process holds the data dir's lock.
var errDataDirInUse = errors.New("another relay process is using this data directory")
