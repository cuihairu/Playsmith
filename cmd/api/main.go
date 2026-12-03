package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"playsmith/internal/auth"
	"playsmith/internal/gateway"
	pb "playsmith/internal/gatewaypb/gen"
	"playsmith/internal/sdk"
)

type Server struct {
	Fabric      sdk.Client
	JWTManager  *auth.Manager
	issueSecret []byte
	identityMap *auth.IdentityRegistry
}

type MintReq struct {
	TokenID string `json:"tokenId"`
	To      string `json:"to"`
	URI     string `json:"uri"`
	Amount  uint64 `json:"amount"`
}

type TransferReq struct {
	TokenID string `json:"tokenId"`
	From    string `json:"from"`
	To      string `json:"to"`
	Amount  uint64 `json:"amount"`
}

type ListReq struct {
	TokenID string `json:"tokenId"`
	Seller  string `json:"seller"`
	Amount  uint64 `json:"amount"`
	Price   uint64 `json:"price"`
}

type BuyReq struct {
	TokenID   string `json:"tokenId"`
	Seller    string `json:"seller"`
	ListingID string `json:"listingId"`
	Buyer     string `json:"buyer"`
	Amount    uint64 `json:"amount"`
}

type ApproveReq struct {
	Owner    string `json:"owner"`
	Operator string `json:"operator"`
	Approved bool   `json:"approved"`
}

type BatchMintReq struct {
	IDs     []string `json:"ids"`
	Tos     []string `json:"tos"`
	Amounts []uint64 `json:"amounts"`
	URIs    []string `json:"uris"`
}

type BatchTransferReq struct {
	IDs     []string `json:"ids"`
	From    string   `json:"from"`
	To      string   `json:"to"`
	Amounts []uint64 `json:"amounts"`
}

type TokenReq struct {
	Subject string `json:"subject"`
	MSPID   string `json:"mspId"`
	Role    string `json:"role"`
}

// maxBodyBytes bounds every request decode: an unbounded JSON decode lets one
// caller pin memory against the server. maxBatchItems keeps the batch
// endpoints from turning one request into a ledger-wide transaction.
const (
	maxBodyBytes  = 1 << 16 // 64 KiB
	maxBatchItems = 100
)

// decodeBody reads and bounds a JSON request body. A body over maxBodyBytes
// answers 413, a malformed body answers 400; both stop the handler.
func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	err := dec.Decode(dst)
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
		return false
	}
	http.Error(w, "invalid request body", http.StatusBadRequest)
	return false
}

func (s *Server) mint(w http.ResponseWriter, r *http.Request) {
	var req MintReq
	if !decodeBody(w, r, &req) {
		return
	}
	res, txID, err := s.Fabric.Submit("playsmith-assets", "Mint", req.TokenID, req.To, req.URI, itoa(req.Amount))
	writeJSON(w, res, txID, err)
}

func (s *Server) transfer(w http.ResponseWriter, r *http.Request) {
	var req TransferReq
	if !decodeBody(w, r, &req) {
		return
	}
	res, txID, err := s.Fabric.Submit("playsmith-assets", "Transfer", req.TokenID, req.From, req.To, itoa(req.Amount))
	writeJSON(w, res, txID, err)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	var req ListReq
	if !decodeBody(w, r, &req) {
		return
	}
	res, txID, err := s.Fabric.Submit("playsmith-assets", "ListForSale", req.TokenID, req.Seller, itoa(req.Amount), itoa(req.Price))
	writeJSON(w, res, txID, err)
}

func (s *Server) buy(w http.ResponseWriter, r *http.Request) {
	var req BuyReq
	if !decodeBody(w, r, &req) {
		return
	}
	res, txID, err := s.Fabric.Submit("playsmith-assets", "Buy", req.TokenID, req.Seller, req.ListingID, req.Buyer, itoa(req.Amount))
	writeJSON(w, res, txID, err)
}

func (s *Server) listPrivate(w http.ResponseWriter, r *http.Request) {
	var req ListReq
	if !decodeBody(w, r, &req) {
		return
	}
	transient := map[string][]byte{"price": []byte(itoa(req.Price))}
	res, txID, err := s.Fabric.SubmitWithTransient("playsmith-assets", "ListForSalePrivate", transient, req.TokenID, req.Seller, itoa(req.Amount))
	writeJSON(w, res, txID, err)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TokenID   string `json:"tokenId"`
		Seller    string `json:"seller"`
		ListingID string `json:"listingId"`
	}
	if !decodeBody(w, r, &body) {
		return
	}
	res, txID, err := s.Fabric.Submit("playsmith-assets", "CancelListing", body.TokenID, body.Seller, body.ListingID)
	writeJSON(w, res, txID, err)
}

func (s *Server) approveAll(w http.ResponseWriter, r *http.Request) {
	var req ApproveReq
	if !decodeBody(w, r, &req) {
		return
	}
	approved := "false"
	if req.Approved {
		approved = "true"
	}
	res, txID, err := s.Fabric.Submit("playsmith-assets", "SetApprovalForAll", req.Owner, req.Operator, approved)
	writeJSON(w, res, txID, err)
}

func (s *Server) uri(w http.ResponseWriter, r *http.Request) {
	tokenID := strings.TrimPrefix(r.URL.Path, "/api/v1/assets/")
	tokenID = strings.TrimSuffix(tokenID, "/uri")
	res, err := s.Fabric.Evaluate("playsmith-assets", "URI", tokenID)
	writeJSON(w, res, "", err)
}

func (s *Server) exists(w http.ResponseWriter, r *http.Request) {
	tokenID := strings.TrimPrefix(r.URL.Path, "/api/v1/assets/")
	tokenID = strings.TrimSuffix(tokenID, "/exists")
	res, err := s.Fabric.Evaluate("playsmith-assets", "Exists", tokenID)
	writeJSON(w, res, "", err)
}

func (s *Server) totalSupply(w http.ResponseWriter, r *http.Request) {
	tokenID := strings.TrimPrefix(r.URL.Path, "/api/v1/assets/")
	tokenID = strings.TrimSuffix(tokenID, "/totalSupply")
	res, err := s.Fabric.Evaluate("playsmith-assets", "TotalSupply", tokenID)
	writeJSON(w, res, "", err)
}

func (s *Server) batchMint(w http.ResponseWriter, r *http.Request) {
	var req BatchMintReq
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.IDs) > maxBatchItems || len(req.Tos) > maxBatchItems || len(req.Amounts) > maxBatchItems || len(req.URIs) > maxBatchItems {
		http.Error(w, "too many batch items", http.StatusBadRequest)
		return
	}
	ids, _ := json.Marshal(req.IDs)
	tos, _ := json.Marshal(req.Tos)
	amts, _ := json.Marshal(req.Amounts)
	uris, _ := json.Marshal(req.URIs)
	res, txID, err := s.Fabric.Submit("playsmith-assets", "BatchMint", string(ids), string(tos), string(amts), string(uris))
	writeJSON(w, res, txID, err)
}

func (s *Server) batchTransfer(w http.ResponseWriter, r *http.Request) {
	var req BatchTransferReq
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.IDs) > maxBatchItems || len(req.Amounts) > maxBatchItems {
		http.Error(w, "too many batch items", http.StatusBadRequest)
		return
	}
	ids, _ := json.Marshal(req.IDs)
	amts, _ := json.Marshal(req.Amounts)
	res, txID, err := s.Fabric.Submit("playsmith-assets", "BatchTransfer", string(ids), req.From, req.To, string(amts))
	writeJSON(w, res, txID, err)
}

func writeJSON(w http.ResponseWriter, res, txID string, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(500)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"result": res, "txId": txID})
}

func itoa(v uint64) string { return fmt.Sprintf("%d", v) }

func main() {
	s := &Server{}
	if v := os.Getenv("FABRIC_GATEWAY_ENDPOINT"); v != "" {
		gc, err := sdk.NewGatewayClient(context.Background(), sdk.Config{
			MSPID:          os.Getenv("FABRIC_MSP_ID"),
			CertPath:       os.Getenv("FABRIC_CERT_PATH"),
			KeyPath:        os.Getenv("FABRIC_KEY_PATH"),
			TLSCertPath:    os.Getenv("FABRIC_TLS_PATH"),
			GatewayAddress: v,
			ChannelName:    os.Getenv("FABRIC_CHANNEL_NAME"),
			ChaincodeName:  "playsmith-assets",
		})
		if err != nil {
			log.Fatalf("Fabric Gateway client: %v", err)
		}
		s.Fabric = gc
	} else {
		s.Fabric = &sdk.NoopClient{}
		log.Printf("FABRIC_GATEWAY_ENDPOINT unset; using NoopClient (dev mode)")
	}
	addr := ":8080"
	if v := os.Getenv("PORT"); v != "" {
		addr = ":" + v
	}
	if os.Getenv("JWT_SECRET") != "" {
		manager, err := auth.NewManager(os.Getenv("JWT_SECRET"), "playsmith", "game-server", time.Hour)
		if err != nil {
			log.Fatalf("JWT auth: %v", err)
		}
		s.JWTManager = manager
		s.issueSecret = []byte(os.Getenv("JWT_SECRET"))
		registry, err := auth.ParseIdentityMap(os.Getenv("JWT_IDENTITY_MAP"))
		if err != nil {
			log.Fatalf("JWT identity map: %v", err)
		}
		s.identityMap = registry
	}
	if v := os.Getenv("GRPC_PORT"); v != "" {
		if s.JWTManager == nil {
			log.Fatal("GRPC_PORT requires JWT_SECRET")
		}
		go func() {
			if err := serveGRPC(":"+v, s.Fabric, s.JWTManager, s.identityMap); err != nil {
				log.Fatalf("gRPC server: %v", err)
			}
		}()
	}
	log.Printf("API listening on %s", addr)
	certFile, keyFile, err := tlsConfig()
	if err != nil {
		log.Fatal(err)
	}
	// Bound server-side reads and writes: without ReadHeaderTimeout a
	// half-open connection pins a goroutine forever, and without WriteTimeout
	// a stalled client holds one for as long as it refuses to read.
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.router(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	// Serve until SIGINT: an interrupt must drain in-flight requests and
	// release the Fabric connection, not just exit mid-write.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	serveErr := make(chan error, 1)
	if certFile != "" && keyFile != "" {
		log.Printf("TLS enabled with cert=%s", certFile)
		go func() { serveErr <- srv.ListenAndServeTLS(certFile, keyFile) }()
	} else {
		log.Printf("TLS not configured; serving plaintext (dev mode)")
		go func() { serveErr <- srv.ListenAndServe() }()
	}
	var serveFailure error
	select {
	case serveFailure = <-serveErr:
	case <-ctx.Done():
		// Bound the drain so one stuck connection cannot hold the process.
		drainCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(drainCtx); err != nil {
			log.Printf("drain: %v", err)
		}
	}
	if serveFailure != nil && !errors.Is(serveFailure, http.ErrServerClosed) {
		log.Fatal(serveFailure)
	}
	if closer, ok := s.Fabric.(interface{ Close() error }); ok {
		if err := closer.Close(); err != nil {
			log.Printf("fabric close: %v", err)
		}
	}
}

func (s *Server) router() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/token", s.issueToken)
	mux.HandleFunc("/api/v1/assets/mint", s.mint)
	mux.HandleFunc("/api/v1/assets/batchMint", s.batchMint)
	mux.HandleFunc("/api/v1/assets/transfer", s.transfer)
	mux.HandleFunc("/api/v1/assets/batchTransfer", s.batchTransfer)
	mux.HandleFunc("/api/v1/assets/approveAll", s.approveAll)
	mux.HandleFunc("/api/v1/market/list", s.list)
	mux.HandleFunc("/api/v1/market/list-private", s.listPrivate)
	mux.HandleFunc("/api/v1/market/cancel", s.cancel)
	mux.HandleFunc("/api/v1/market/buy", s.buy)
	mux.HandleFunc("/api/v1/assets/", s.assetRoute)
	return s.authMiddleware(mux)
}

func (s *Server) issueToken(w http.ResponseWriter, r *http.Request) {
	if s.JWTManager == nil {
		http.Error(w, "JWT auth not enabled", 500)
		return
	}
	if len(s.issueSecret) == 0 || subtle.ConstantTimeCompare(s.issueSecret, []byte(r.Header.Get("X-Issue-Secret"))) != 1 {
		http.Error(w, "invalid issue secret", http.StatusUnauthorized)
		return
	}
	var req TokenReq
	if !decodeBody(w, r, &req) {
		return
	}
	// Never mint a token for a caller the subject map does not accept: such a
	// token would only be rejected at request time, and an unbound subject is
	// a configuration typo worth failing on at issuance. A nil registry (map
	// unset) enforces nothing, preserving the pre-mapping behavior.
	claims := &auth.Claims{MSPID: req.MSPID, Role: req.Role}
	claims.Subject = req.Subject
	if err := s.identityMap.Check(claims); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	token, err := s.JWTManager.Issue(req.Subject, req.MSPID, req.Role)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	writeJSON(w, token, "", nil)
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/auth/token" || s.JWTManager == nil {
			next.ServeHTTP(w, r)
			return
		}
		authz := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if len(authz) <= len(prefix) || !strings.HasPrefix(authz, prefix) {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		claims, err := s.JWTManager.Validate(authz[len(prefix):])
		if err != nil {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}
		// Bind the JWT identity to per-operation authorization: every call
		// requires a non-empty mspId/role, and role-gated operations (Mint,
		// BatchMint) require role=MINTER.
		if err := claims.Authorize(gatewayOperation(r.URL.Path)); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		// Enforce the trusted subject mapping when one is configured
		// (JWT_IDENTITY_MAP); a nil registry enforces nothing.
		if err := s.identityMap.Check(claims); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// gatewayOperation maps a REST path to its gateway operation name for
// Claims.Authorize. Query routes return "" (identity presence is still
// required by Authorize).
func gatewayOperation(path string) string {
	switch path {
	case "/api/v1/assets/mint":
		return "Mint"
	case "/api/v1/assets/batchMint":
		return "BatchMint"
	case "/api/v1/assets/transfer":
		return "Transfer"
	case "/api/v1/assets/batchTransfer":
		return "BatchTransfer"
	case "/api/v1/assets/approveAll":
		return "ApproveAll"
	case "/api/v1/market/list":
		return "ListForSale"
	case "/api/v1/market/list-private":
		return "ListForSalePrivate"
	case "/api/v1/market/cancel":
		return "CancelListing"
	case "/api/v1/market/buy":
		return "Buy"
	}
	return ""
}

// operationFromFullMethod extracts the operation name from a gRPC full method
// (e.g. /playsmith.v1.Gateway/Mint -> "Mint").
func operationFromFullMethod(fullMethod string) string {
	if i := strings.LastIndex(fullMethod, "/"); i >= 0 {
		return fullMethod[i+1:]
	}
	return fullMethod
}

func serveGRPC(addr string, fabric sdk.Client, manager *auth.Manager, registry *auth.IdentityRegistry) error {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	opts := []grpc.ServerOption{grpc.ChainUnaryInterceptor(grpcAuthUnaryInterceptor(manager, registry))}
	certFile, keyFile, err := tlsConfig()
	if err != nil {
		return err
	}
	if certFile != "" && keyFile != "" {
		creds, err := credentials.NewServerTLSFromFile(certFile, keyFile)
		if err != nil {
			return err
		}
		opts = append(opts, grpc.Creds(creds))
	}
	server := grpc.NewServer(opts...)
	pb.RegisterGatewayServer(server, &gateway.Service{Fabric: fabric})
	log.Printf("gRPC listening on %s", addr)
	return server.Serve(listener)
}

func grpcAuthUnaryInterceptor(manager *auth.Manager, registry *auth.IdentityRegistry) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, ok := metadata.FromIncomingContext(ctx)
		if !ok {
			return nil, status.Error(codes.Unauthenticated, "missing metadata")
		}
		vals := md.Get("authorization")
		const prefix = "Bearer "
		if len(vals) != 1 || len(vals[0]) <= len(prefix) || !strings.HasPrefix(vals[0], prefix) {
			return nil, status.Error(codes.Unauthenticated, "missing bearer token")
		}
		claims, err := manager.Validate(strings.TrimPrefix(vals[0], prefix))
		if err != nil {
			return nil, status.Error(codes.Unauthenticated, "invalid token")
		}
		// Bind the JWT identity to per-operation authorization: every call
		// requires a non-empty mspId/role, and role-gated operations (Mint,
		// BatchMint) require role=MINTER.
		if err := claims.Authorize(operationFromFullMethod(info.FullMethod)); err != nil {
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
		// Enforce the trusted subject mapping when one is configured
		// (JWT_IDENTITY_MAP); a nil registry enforces nothing.
		if err := registry.Check(claims); err != nil {
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
		return handler(ctx, req)
	}
}

func (s *Server) assetRoute(w http.ResponseWriter, r *http.Request) {
	// expect /api/v1/assets/{tokenId}/balance/{owner}
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	// crude parse
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/assets/"), "/")
	if len(parts) == 2 && parts[1] == "uri" {
		res, err := s.Fabric.Evaluate("playsmith-assets", "URI", parts[0])
		writeJSON(w, res, "", err)
		return
	}
	if len(parts) == 2 && parts[1] == "exists" {
		res, err := s.Fabric.Evaluate("playsmith-assets", "Exists", parts[0])
		writeJSON(w, res, "", err)
		return
	}
	if len(parts) == 2 && parts[1] == "totalSupply" {
		res, err := s.Fabric.Evaluate("playsmith-assets", "TotalSupply", parts[0])
		writeJSON(w, res, "", err)
		return
	}
	if len(parts) == 3 && parts[1] == "balance" {
		// /{tokenId}/balance/{owner} splits into 3 segments
		tokenID := parts[0]
		owner := parts[2]
		res, err := s.Fabric.Evaluate("playsmith-assets", "BalanceOf", tokenID, owner)
		writeJSON(w, res, "", err)
		return
	}
	http.NotFound(w, r)
}

// tlsPaths returns the TLS certificate and key paths from the environment.
// When either is empty, TLS is not configured and the server listens plaintext.
func tlsPaths() (string, string) {
	return os.Getenv("TLS_CERT_PATH"), os.Getenv("TLS_KEY_PATH")
}

// tlsConfig resolves the TLS material and fails on a half-configured deployment.
// Requiring both paths to be set together is what keeps a deployment that meant
// to be TLS-encrypted from quietly serving bearer tokens and the signing secret
// over plaintext because one of the two paths was missed.
func tlsConfig() (certFile, keyFile string, err error) {
	certFile, keyFile = tlsPaths()
	switch {
	case certFile != "" && keyFile != "":
		return certFile, keyFile, nil
	case certFile == "" && keyFile == "":
		return "", "", nil
	case certFile == "":
		return "", "", errors.New("TLS_KEY_PATH is set but TLS_CERT_PATH is not; set both or neither")
	default:
		return "", "", errors.New("TLS_CERT_PATH is set but TLS_KEY_PATH is not; set both or neither")
	}
}
