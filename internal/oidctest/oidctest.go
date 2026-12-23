// Package oidctest is an OpenID Connect issuer for tests and the dashboard's browser tests: discovery,
// keys, an authorize page that signs in one of its users at a click (or at once, for the user the
// test chose), the token exchange with a signed ID token, and the end of a session. Never for
// production: it trusts every client.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"time"
)

// User is a person the issuer can sign in.
type User struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
}

// Issuer is a running issuer.
type Issuer struct {
	server   *httptest.Server
	key      *rsa.PrivateKey
	clientID string

	mutex sync.Mutex
	users []User
	next  string                 // the subject the next authorize signs in at once; "" shows the page
	codes map[string]pendingCode // code -> what it was issued for
}

type pendingCode struct {
	user  User
	nonce string
}

// Start starts an issuer on a loopback port for the client id; Close stops it.
func Start(clientID string, users ...User) (*Issuer, error) {
	issuer, err := newIssuer(clientID, users)
	if err != nil {
		return nil, err
	}
	issuer.server.Start()
	return issuer, nil
}

// StartAt starts an issuer that listens on address and calls itself url: for one that other hosts reach.
func StartAt(address, url, clientID string, users ...User) (*Issuer, error) {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err
	}
	issuer, err := newIssuer(clientID, users)
	if err != nil {
		return nil, errors.Join(err, listener.Close())
	}
	_ = issuer.server.Listener.Close()
	issuer.server.Listener = listener
	issuer.server.Start()
	issuer.server.URL = url
	return issuer, nil
}

func newIssuer(clientID string, users []User) (*Issuer, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	issuer := &Issuer{key: key, clientID: clientID, users: users, codes: map[string]pendingCode{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", issuer.discovery)
	mux.HandleFunc("GET /keys", issuer.keys)
	mux.HandleFunc("GET /authorize", issuer.authorize)
	mux.HandleFunc("POST /authorize", issuer.approve)
	mux.HandleFunc("POST /token", issuer.token)
	mux.HandleFunc("GET /end_session", issuer.endSession)
	issuer.server = httptest.NewUnstartedServer(mux)
	return issuer, nil
}

// URL is the issuer's URL.
func (i *Issuer) URL() string { return i.server.URL }

// Close stops the issuer.
func (i *Issuer) Close() { i.server.Close() }

// SignInNext makes the next authorize sign the user of subject in without a page.
func (i *Issuer) SignInNext(subject string) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	i.next = subject
}

// AddUser adds a user the page offers.
func (i *Issuer) AddUser(user User) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	i.users = append(i.users, user)
}

func (i *Issuer) discovery(writer http.ResponseWriter, _ *http.Request) {
	writeJSON(writer, map[string]any{
		"issuer": i.server.URL, "authorization_endpoint": i.server.URL + "/authorize", "token_endpoint": i.server.URL + "/token",
		"jwks_uri": i.server.URL + "/keys", "end_session_endpoint": i.server.URL + "/end_session",
		"response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"}, "token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
		"code_challenge_methods_supported": []string{"S256"},
	})
}

func (i *Issuer) keys(writer http.ResponseWriter, _ *http.Request) {
	public := i.key.PublicKey
	writeJSON(writer, map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "test",
		"n": base64.RawURLEncoding.EncodeToString(public.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(public.E)).Bytes()),
	}}})
}

var page = template.Must(template.New("authorize").Parse(`<!doctype html><html lang="en"><head><title>Test issuer</title></head>
<body><h1>Sign in to the test issuer</h1><form method="post" action="/authorize">
<input type="hidden" name="redirect_uri" value="{{.Redirect}}"><input type="hidden" name="state" value="{{.State}}">
<input type="hidden" name="nonce" value="{{.Nonce}}">
{{range .Users}}<button type="submit" name="subject" value="{{.Subject}}">Sign in as {{.Email}}</button>{{end}}
</form></body></html>`))

func (i *Issuer) authorize(writer http.ResponseWriter, request *http.Request) {
	query := request.URL.Query()
	if query.Get("client_id") != i.clientID || query.Get("response_type") != "code" {
		http.Error(writer, "unknown client or response type", http.StatusBadRequest)
		return
	}
	i.mutex.Lock()
	next := i.next
	i.next = ""
	users := append([]User(nil), i.users...)
	i.mutex.Unlock()
	if next != "" {
		i.redirectWithCode(writer, request, query.Get("redirect_uri"), query.Get("state"), query.Get("nonce"), next)
		return
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = page.Execute(writer, map[string]any{"Redirect": query.Get("redirect_uri"), "State": query.Get("state"),
		"Nonce": query.Get("nonce"), "Users": users})
}

func (i *Issuer) approve(writer http.ResponseWriter, request *http.Request) {
	if err := request.ParseForm(); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	i.redirectWithCode(writer, request, request.PostForm.Get("redirect_uri"), request.PostForm.Get("state"),
		request.PostForm.Get("nonce"), request.PostForm.Get("subject"))
}

func (i *Issuer) redirectWithCode(writer http.ResponseWriter, request *http.Request, redirect, state, nonce, subject string) {
	user, ok := i.user(subject)
	target, err := url.Parse(redirect)
	if !ok || err != nil {
		http.Error(writer, "unknown user or redirect", http.StatusBadRequest)
		return
	}
	code := rand.Text()
	i.mutex.Lock()
	i.codes[code] = pendingCode{user: user, nonce: nonce}
	i.mutex.Unlock()
	values := target.Query()
	values.Set("code", code)
	values.Set("state", state)
	target.RawQuery = values.Encode()
	http.Redirect(writer, request, target.String(), http.StatusFound)
}

func (i *Issuer) user(subject string) (User, bool) {
	i.mutex.Lock()
	defer i.mutex.Unlock()
	for _, user := range i.users {
		if user.Subject == subject {
			return user, true
		}
	}
	return User{}, false
}

func (i *Issuer) token(writer http.ResponseWriter, request *http.Request) {
	if err := request.ParseForm(); err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	i.mutex.Lock()
	pending, ok := i.codes[request.PostForm.Get("code")]
	delete(i.codes, request.PostForm.Get("code"))
	i.mutex.Unlock()
	if !ok {
		writer.WriteHeader(http.StatusBadRequest)
		writeJSON(writer, map[string]string{"error": "invalid_grant"})
		return
	}
	now := time.Now()
	claims := map[string]any{
		"iss": i.server.URL, "sub": pending.user.Subject, "aud": i.clientID, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
		"nonce": pending.nonce, "email": pending.user.Email, "email_verified": pending.user.EmailVerified, "name": pending.user.Name,
		"preferred_username": strings.Split(pending.user.Email, "@")[0],
	}
	idToken, err := i.sign(claims)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(writer, map[string]any{"access_token": rand.Text(), "token_type": "Bearer", "expires_in": 3600, "id_token": idToken})
}

func (i *Issuer) endSession(writer http.ResponseWriter, request *http.Request) {
	target := request.URL.Query().Get("post_logout_redirect_uri")
	if target == "" {
		_, _ = writer.Write([]byte("signed out\n"))
		return
	}
	http.Redirect(writer, request, target, http.StatusFound)
}

func (i *Issuer) sign(claims map[string]any) (string, error) {
	header, err := json.Marshal(map[string]string{"alg": "RS256", "kid": "test", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signed := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, i.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func writeJSON(writer http.ResponseWriter, value any) {
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(value)
}
