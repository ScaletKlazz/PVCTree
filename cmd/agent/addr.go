package main

import "net"

func splitPort(listen string) (host, port string, err error) { return net.SplitHostPort(listen) }
