package kv

import (
	"net"
	"time"
)

func dialer() net.Dialer { return net.Dialer{Timeout: dialTimeout, KeepAlive: time.Minute} }
