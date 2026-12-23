package main

import (
	"fmt"
	"log"
	"net"

	xbsidecarserver "github.com/percona/percona-xtradb-cluster-operator/pkg/xtrabackup/server"
)

func main() {
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", xbsidecarserver.DefaultPort))
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}
	defer lis.Close()

	grpcServ, err := xbsidecarserver.NewGRPCServer()
	if err != nil {
		log.Fatalf("failed to create server: %v", err)
	}

	log.Printf("server listening at %v", lis.Addr())
	if err := grpcServ.Serve(lis); err != nil {
		log.Fatalf("failed to serve: %v", err)
	}
}
