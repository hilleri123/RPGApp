// table-relay carries the bot's sound through a Russian server.
//
// It is a TURN server that listens on TCP on the loopback only: the bot reaches it through
// an SSH tunnel. It relays to public addresses only, so it opens no way into this machine
// or its network.
package main

import (
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/pion/turn/v4"
)

const realm = "table"

func public(ip net.IP) bool {
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast()
}

func main() {
	listen := os.Getenv("TABLE_RELAY_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:3478"
	}
	own := net.ParseIP(os.Getenv("TABLE_RELAY_IP"))
	password := os.Getenv("TABLE_RELAY_PASSWORD")
	if own == nil || password == "" {
		log.Fatal("нужны TABLE_RELAY_IP и TABLE_RELAY_PASSWORD")
	}
	socket, err := net.Listen("tcp4", listen)
	if err != nil {
		log.Fatal(err)
	}
	key := turn.GenerateAuthKey("table", realm, password)
	server, err := turn.NewServer(turn.ServerConfig{
		Realm: realm,
		AuthHandler: func(username, _ string, _ net.Addr) ([]byte, bool) {
			return key, username == "table"
		},
		ListenerConfigs: []turn.ListenerConfig{{
			Listener:              socket,
			RelayAddressGenerator: &turn.RelayAddressGeneratorStatic{RelayAddress: own, Address: "0.0.0.0"},
			PermissionHandler: func(_ net.Addr, peer net.IP) bool {
				return public(peer) && !peer.Equal(own)
			},
		}},
	})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("ретранслятор звука слушает %s", listen)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	_ = server.Close()
}
