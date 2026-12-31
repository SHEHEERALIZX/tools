package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type Config struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	SSHHost        string `json:"sshHost"`
	SSHPort        int    `json:"sshPort"`
	SSHUser        string `json:"sshUser"`
	PrivateKeyPath string `json:"privateKeyPath"`
	KnownHostsPath string `json:"knownHostsPath"`
	LocalAddress   string `json:"localAddress"`
	LocalPort      int    `json:"localPort"`
	RemoteHost     string `json:"remoteHost"`
	RemotePort     int    `json:"remotePort"`
}

type Status struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
	Since string `json:"since,omitempty"`
}

type Tunnel struct {
	cfg      Config
	mu       sync.Mutex
	client   *ssh.Client
	listener net.Listener
	cancel   context.CancelFunc
	status   Status
}

type Store struct {
	mu      sync.RWMutex
	items   map[string]Config
	tunnels map[string]*Tunnel
	path    string
}

func main() {
	dataDir, err := os.UserConfigDir()
	if err != nil { log.Fatal(err) }
	dataDir = filepath.Join(dataDir, "go-ssh-tunnel-manager")
	if err := os.MkdirAll(dataDir, 0700); err != nil { log.Fatal(err) }

	store := &Store{items: map[string]Config{}, tunnels: map[string]*Tunnel{}, path: filepath.Join(dataDir, "connections.json")}
	if err := store.load(); err != nil { log.Fatalf("load config: %v", err) }

	mux := http.NewServeMux()
	mux.HandleFunc("/api/connections", store.connectionsHandler)
	mux.HandleFunc("/api/connections/", store.connectionHandler)
	mux.Handle("/", http.FileServer(http.Dir("web")))

	addr := os.Getenv("TUNNEL_MANAGER_ADDR")
	if addr == "" { addr = "127.0.0.1:8787" }
	server := &http.Server{Addr: addr, Handler: securityHeaders(mux), ReadHeaderTimeout: 5*time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		store.stopAll()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}()
	log.Printf("SSH Tunnel Manager listening at http://%s", addr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) { log.Fatal(err) }
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func (s *Store) load() error {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) { return nil }
	if err != nil { return err }
	return json.Unmarshal(b, &s.items)
}

func (s *Store) persistLocked() error {
	b, err := json.MarshalIndent(s.items, "", "  ")
	if err != nil { return err }
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0600); err != nil { return err }
	return os.Rename(tmp, s.path)
}

func (s *Store) connectionsHandler(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.mu.RLock()
		out := make([]map[string]any, 0, len(s.items))
		for id, c := range s.items { out = append(out, s.view(id, c)) }
		s.mu.RUnlock()
		writeJSON(w, out)
	case http.MethodPost:
		var c Config
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&c); err != nil { http.Error(w, err.Error(), 400); return }
		if err := validate(c); err != nil { http.Error(w, err.Error(), 400); return }
		c.ID = newID()
		s.mu.Lock()
		s.items[c.ID] = c
		err := s.persistLocked()
		s.mu.Unlock()
		if err != nil { http.Error(w, err.Error(), 500); return }
		writeJSON(w, s.view(c.ID, c))
	default: methodNotAllowed(w)
	}
}

func (s *Store) connectionHandler(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/connections/"), "/"), "/")
	if len(parts) == 0 || parts[0] == "" { http.NotFound(w,r); return }
	id := parts[0]
	s.mu.RLock(); c, ok := s.items[id]; s.mu.RUnlock()
	if !ok { http.NotFound(w,r); return }
	if len(parts) == 2 && (parts[1] == "start" || parts[1] == "stop" || parts[1] == "test") {
		if r.Method != http.MethodPost { methodNotAllowed(w); return }
		var err error
		switch parts[1] {
		case "start": err = s.start(id, c)
		case "stop": s.stop(id)
		case "test": err = testSSH(c)
		}
		if err != nil { http.Error(w, err.Error(), 400); return }
		writeJSON(w, s.view(id,c)); return
	}
	if len(parts) != 1 { http.NotFound(w,r); return }
	switch r.Method {
	case http.MethodPut:
		var next Config
		if err := json.NewDecoder(http.MaxBytesReader(w,r.Body,1<<20)).Decode(&next); err != nil { http.Error(w,err.Error(),400); return }
		if err := validate(next); err != nil { http.Error(w,err.Error(),400); return }
		s.stop(id); next.ID = id
		s.mu.Lock(); s.items[id] = next; err := s.persistLocked(); s.mu.Unlock()
		if err != nil { http.Error(w,err.Error(),500); return }
		writeJSON(w,s.view(id,next))
	case http.MethodDelete:
		s.stop(id)
		s.mu.Lock(); delete(s.items,id); err := s.persistLocked(); s.mu.Unlock()
		if err != nil { http.Error(w,err.Error(),500); return }
		w.WriteHeader(http.StatusNoContent)
	default: methodNotAllowed(w)
	}
}

func validate(c Config) error {
	if strings.TrimSpace(c.Name)=="" || strings.TrimSpace(c.SSHHost)=="" || strings.TrimSpace(c.SSHUser)=="" { return fmt.Errorf("name, SSH host and SSH user are required") }
	if c.SSHPort < 1 || c.SSHPort > 65535 || c.LocalPort < 1 || c.LocalPort > 65535 || c.RemotePort < 1 || c.RemotePort > 65535 { return fmt.Errorf("ports must be between 1 and 65535") }
	if c.PrivateKeyPath == "" || c.KnownHostsPath == "" { return fmt.Errorf("private key path and known_hosts path are required") }
	if c.LocalAddress == "" { c.LocalAddress = "127.0.0.1" }
	if net.ParseIP(c.LocalAddress) == nil { return fmt.Errorf("local address must be an IP address") }
	if c.RemoteHost == "" { return fmt.Errorf("remote host is required") }
	return nil
}

func sshConfig(c Config) (*ssh.ClientConfig,error) {
	key, err := os.ReadFile(c.PrivateKeyPath); if err != nil { return nil, fmt.Errorf("read private key: %w",err) }
	signer, err := ssh.ParsePrivateKey(key); if err != nil { return nil, fmt.Errorf("parse private key: %w",err) }
	hostKeyCallback, err := knownhosts.New(c.KnownHostsPath); if err != nil { return nil, fmt.Errorf("load known_hosts: %w",err) }
	return &ssh.ClientConfig{User:c.SSHUser, Auth:[]ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback:hostKeyCallback, Timeout:10*time.Second},nil
}

func dialSSH(c Config) (*ssh.Client,error) {
	cfg,err := sshConfig(c); if err != nil { return nil,err }
	return ssh.Dial("tcp", net.JoinHostPort(c.SSHHost,strconv.Itoa(c.SSHPort)),cfg)
}
func testSSH(c Config) error { cl,err:=dialSSH(c); if err!=nil{return err}; return cl.Close() }

func (s *Store) start(id string, c Config) error {
	s.stop(id)
	client,err:=dialSSH(c); if err!=nil { s.setStatus(id,Status{State:"error",Error:err.Error()}); return err }
	addr:=c.LocalAddress; if addr=="" { addr="127.0.0.1" }
	ln,err:=net.Listen("tcp",net.JoinHostPort(addr,strconv.Itoa(c.LocalPort)))
	if err!=nil { _=client.Close(); s.setStatus(id,Status{State:"error",Error:err.Error()}); return err }
	ctx,cancel:=context.WithCancel(context.Background())
	t:=&Tunnel{cfg:c,client:client,listener:ln,cancel:cancel,status:Status{State:"active",Since:time.Now().Format(time.RFC3339)}}
	s.mu.Lock(); s.tunnels[id]=t; s.mu.Unlock()
	go t.acceptLoop(ctx,func(st Status){s.setStatus(id,st)})
	return nil
}

func (t *Tunnel) acceptLoop(ctx context.Context, update func(Status)) {
	for {
		conn,err:=t.listener.Accept()
		if err!=nil {
			select { case <-ctx.Done(): return; default: }
			update(Status{State:"error",Error:err.Error()}); return
		}
		go t.forward(conn,update)
	}
}
func (t *Tunnel) forward(local net.Conn, update func(Status)) {
	defer local.Close()
	remote,err:=t.client.Dial("tcp",net.JoinHostPort(t.cfg.RemoteHost,strconv.Itoa(t.cfg.RemotePort)))
	if err!=nil { update(Status{State:"error",Error:err.Error()}); return }
	defer remote.Close()
	done:=make(chan struct{},2)
	go func(){_,_=io.Copy(remote,local); done<-struct{}{}}()
	go func(){_,_=io.Copy(local,remote); done<-struct{}{}}()
	<-done
}
func (s *Store) stop(id string) {
	s.mu.Lock(); t:=s.tunnels[id]; delete(s.tunnels,id); s.mu.Unlock()
	if t!=nil { t.cancel(); _=t.listener.Close(); _=t.client.Close() }
}
func (s *Store) stopAll() { s.mu.RLock(); ids:=make([]string,0,len(s.tunnels)); for id:=range s.tunnels{ids=append(ids,id)}; s.mu.RUnlock(); for _,id:=range ids{s.stop(id)} }
func (s *Store) setStatus(id string, st Status) { s.mu.RLock(); t:=s.tunnels[id]; s.mu.RUnlock(); if t!=nil { t.mu.Lock(); t.status=st; t.mu.Unlock() } }
func (s *Store) view(id string,c Config) map[string]any {
	s.mu.RLock(); t:=s.tunnels[id]; s.mu.RUnlock()
	st:=Status{State:"stopped"}
	if t!=nil { t.mu.Lock(); st=t.status; t.mu.Unlock() }
	return map[string]any{"config":c,"status":st}
}
func newID() string { b:=make([]byte,8); if _,err:=rand.Read(b); err!=nil{return strconv.FormatInt(time.Now().UnixNano(),16)}; return hex.EncodeToString(b) }
func writeJSON(w http.ResponseWriter,v any){w.Header().Set("Content-Type","application/json"); _=json.NewEncoder(w).Encode(v)}
func methodNotAllowed(w http.ResponseWriter){http.Error(w,"method not allowed",http.StatusMethodNotAllowed)}
