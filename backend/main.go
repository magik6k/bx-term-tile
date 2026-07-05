// Package main is the bx-term-tile backend: a pty-backed terminal reachable
// over WebSocket at GET /ws. Each connection spawns its own shell inside
// this component's sandbox.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	xbin "github.com/magik6k/xbin/sdk"
)

func main() {
	log.SetPrefix("bx-term-tile: ")
	log.Println("terminal backend starting")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", info)
	mux.HandleFunc("GET /ws", handleWS)

	xbin.Serve(mux)
}

func info(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"component":%q,"service":"pty-terminal","ws":"/ws"}`+"\n", xbin.Self())
}

func handleWS(w http.ResponseWriter, r *http.Request) {
	if !wsIsUpgrade(r) {
		http.Error(w, `{"error":"websocket upgrade required"}`, http.StatusBadRequest)
		return
	}
	c, err := wsUpgrade(w, r)
	if err != nil {
		log.Println("ws upgrade:", err)
		return
	}
	defer c.Close()
	runSession(c)
}

// runSession spawns a shell on a pty and bridges it to the WebSocket:
//   - client → server binary frames  = raw keystrokes → pty master
//   - client → server text frames    = JSON control {"op":"resize","cols","rows"}
//   - server → client binary frames   = pty output → terminal
//   - server → client text frames     = JSON control {"op":"exit"} on shell exit
func runSession(c *wsConn) {
	master, slave, name, err := ptyOpen()
	if err != nil {
		log.Println("pty:", err)
		c.writeText(`{"op":"error","message":"cannot open pty"}`)
		return
	}
	defer master.Close()

	// The shell's HOME is the persistent rw directory backing the "home"
	// sqlite resource (its file path's parent). Falls back to /tmp.
	home := "/tmp"
	if resPath := os.Getenv("XBIN_RES_HOME"); resPath != "" {
		if dir := filepath.Dir(resPath); dir != "" {
			if _, err := os.Stat(dir); err == nil {
				home = dir
			}
		}
	}

	// Try each candidate shell; the sandbox rootfs may lack bash or its
	// dynamic linker, so fall back to whatever actually starts.
	var cmd *exec.Cmd
	var shell string
	for _, sh := range candidateShells() {
		c2 := exec.Command(sh)
		c2.Stdin = slave
		c2.Stdout = slave
		c2.Stderr = slave
		c2.Dir = home
		c2.Env = append(os.Environ(),
			"TERM=xterm-256color",
			"HOME="+home,
		)
		// New session + controlling tty so job control (Ctrl-C) works.
		c2.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
		if err := c2.Start(); err != nil {
			log.Printf("start %s: %v (trying next)", sh, err)
			continue
		}
		cmd, shell = c2, sh
		break
	}
	if cmd == nil {
		log.Printf("no shell could be started; PATH=%s", os.Getenv("PATH"))
		c.writeText(`{"op":"error","message":"cannot start shell"}`)
		return
	}
	slave.Close() // parent doesn't need the slave
	ptySetSize(master.Fd(), 80, 24)
	log.Printf("session pid=%d shell=%s pty=%s home=%s", cmd.Process.Pid, shell, name, home)

	// pty → ws (closes the conn on shell exit so the read loop unblocks)
	ptyDone := make(chan struct{})
	go func() {
		defer close(ptyDone)
		buf := make([]byte, 8192)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				if werr := c.writeBinary(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				break
			}
		}
		c.writeText(`{"op":"exit"}`)
		c.Close()
	}()

	// ws → pty
loop:
	for {
		op, payload, err := c.readFrame()
		if err != nil {
			break
		}
		switch op {
		case opBinary:
			if _, err := master.Write(payload); err != nil {
				break loop
			}
		case opText:
			var m struct {
				Op   string `json:"op"`
				Cols uint16 `json:"cols"`
				Rows uint16 `json:"rows"`
			}
			if json.Unmarshal(payload, &m) == nil && m.Op == "resize" {
				ptySetSize(master.Fd(), m.Cols, m.Rows)
			}
		case opClose:
			break loop
		case opPing:
			c.writeFrame(opPong, payload)
		}
	}

	master.Close()
	<-ptyDone
	_ = cmd.Wait()
}

func candidateShells() []string {
	out := []string{}
	for _, s := range []string{"bash", "sh", "/bin/sh", "busybox", "ash", "dash"} {
		if p, err := exec.LookPath(s); err == nil {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		out = []string{"/bin/sh"}
	}
	return out
}
