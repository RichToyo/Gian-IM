module github.com/RichToyo/Gian-IM/server

go 1.26.4

replace github.com/RichToyo/Gian-IM => ..

require (
	github.com/RichToyo/Gian-IM v0.0.0
	github.com/go-sql-driver/mysql v1.11.0
	github.com/gorilla/websocket v1.5.3
	golang.org/x/crypto v0.61.0
)

require (
	filippo.io/edwards25519 v1.2.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
)
