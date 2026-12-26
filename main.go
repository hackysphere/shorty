package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/alexedwards/argon2id"
	_ "github.com/ncruces/go-sqlite3/driver"
	"golang.org/x/net/idna"
)

const jsDateTimeFormat = "2006-01-02T15:04"
const slugCharset = "abcdefghkmnpqrstuvwxyz"
const passwordCharset = `abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890~!@#$%^&*_+-=(){}[]<>/\'",.:;`

const rateLimitAuthLimit = 30 // rate limit per minute per IP

var restrictedSlugs = []string{"admin", "favicon.ico"}
var shortyVersion = func() string { i, _ := debug.ReadBuildInfo(); return i.Main.Version }()

var config = struct {
	DataDir string
	LogIp   bool
	Port    int
	NoAuth  bool
}{"data", true, 7291, false}
var logger *slog.Logger

var auth *authManager
var db *ShortyDB

//go:embed 404.html
var html404 string

//go:embed login.html
var htmlLogin string

//go:embed admin.tmpl
var templateAdminFile string
var templateAdmin = template.Must(
	template.
		New("templateadmin").
		Funcs(template.FuncMap{
			"CurrentUTCDateTime": func() string { return time.Now().UTC().Format(time.DateTime) },
			"ShortyVersion":      func() string { return shortyVersion },
			"ShortenURL": func(u string) string {
				if len(u) < 45 {
					return u
				}
				return string(u[:45]) + "..."
			},
		}).
		Parse(templateAdminFile),
)

// fields must be exported so that html/template can access them
type templateAdminData struct {
	NoticeError  string
	NoticeCreate string
	NoticeInfo   string

	Domains []Domain
	Links   []Link
}

// WriteTemplate parses admin template, returns true if successful, false if not
func (d *templateAdminData) WriteTemplate(w http.ResponseWriter) {
	sendError := func(text string, err error) {
		w.WriteHeader(500)
		io.WriteString(w, "Internal Server Error!!")
		logger.Error(text + ": " + err.Error())
	}

	domains, err := db.GetDomains()
	if err != nil {
		sendError("Error when getting domains for admin template", err)
		return
	}
	links, err := db.GetLinks()
	if err != nil {
		sendError("Error when getting links for admin template", err)
		return
	}

	d.Domains = domains
	d.Links = links
	buf := bytes.NewBufferString("")
	err = templateAdmin.Execute(buf, d)
	if err != nil {
		sendError("Error when executing admin template", err)
		return
	}

	_, err = buf.WriteTo(w)
	if err != nil {
		logger.Error("Failed to write out of admin template buffer")
	}
}

var ErrAuthSessionExpired = errors.New("session has expired")

type rateLimitSession struct {
	requestCount int
	initialTS    time.Time
}

type authManager struct {
	hashFile    *os.File
	hash        string
	hashLock    sync.RWMutex // to be locked when accessing hashFile or hash
	db          *ShortyDB
	rateLimitDB map[string]rateLimitSession
	rlDBLock    sync.RWMutex // to be locked when accessing rateLimitDB
}

func newAuthManager(hashFilePath string, shortyDB *ShortyDB) (*authManager, error) {
	hashFile, err := os.OpenFile(hashFilePath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}

	hashBytes, err := io.ReadAll(hashFile)
	if err != nil {
		return nil, err
	}

	hash := strings.TrimSpace(string(hashBytes))
	if len(hash) == 0 {
		randomPassword := generateRandomString(passwordCharset, 16)
		newHash, err := argon2id.CreateHash(randomPassword, argon2id.DefaultParams)
		if err != nil {
			return nil, err
		}

		if _, err := hashFile.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		if _, err := io.WriteString(hashFile, newHash); err != nil {
			return nil, err
		}
		hash = newHash
		fmt.Printf("Generated initial password: %v\nMake sure to change it!!!\n", randomPassword)
	} else {
		if _, _, _, err := argon2id.DecodeHash(hash); err != nil {
			return nil, err
		}
	}

	am := authManager{
		hashFile:    hashFile,
		hash:        hash,
		db:          shortyDB,
		rateLimitDB: make(map[string]rateLimitSession),
	}
	return &am, nil
}

// returns true if ip is over rate limit
func (am *authManager) CheckRateLimit(ip string) bool {
	am.rlDBLock.RLock()
	defer am.rlDBLock.RUnlock()

	elem, ok := am.rateLimitDB[ip]
	if !ok {
		return false
	}
	if time.Now().After(elem.initialTS.Add(time.Minute)) {
		// "deletion" is handled in RateLimitAdd when the request count needs to be updated again
		return false
	}
	if elem.requestCount < rateLimitAuthLimit {
		return false
	}
	return true
}

func (am *authManager) IncrementRateLimit(ip string) {
	am.rlDBLock.Lock()
	defer am.rlDBLock.Unlock()

	requestCount := 1
	initialTS := time.Now()
	elem, ok := am.rateLimitDB[ip]
	if ok && time.Now().Before(elem.initialTS.Add(time.Minute)) {
		requestCount = elem.requestCount + 1
		initialTS = elem.initialTS
	}
	am.rateLimitDB[ip] = rateLimitSession{
		requestCount: requestCount,
		initialTS:    initialTS,
	}
}

func (am *authManager) ValidatePassword(password string) bool {
	am.hashLock.RLock()
	defer am.hashLock.RUnlock()

	ok, err := argon2id.ComparePasswordAndHash(password, am.hash)
	if err != nil {
		logger.Error(fmt.Sprintf("Could not validate password: %v", err))
		return false
	}
	return ok
}

func (am *authManager) ChangePassword(password string) error {
	if len(password) == 0 {
		return errors.New("password is blank")
	}

	am.hashLock.Lock()
	defer am.hashLock.Unlock()

	hash, err := argon2id.CreateHash(password, argon2id.DefaultParams)
	if err != nil {
		return err
	}
	if err := am.hashFile.Truncate(0); err != nil {
		return err
	}
	if _, err := am.hashFile.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.WriteString(am.hashFile, hash); err != nil {
		return err
	}
	am.hash = hash
	return nil
}

func (am *authManager) ValidateSession(id string) error {
	b64ID := base64Hash(id)
	session, err := am.db.GetAuthSession(b64ID)
	if err != nil {
		return err
	}
	if time.Now().After(session.Expiry) {
		am.db.DeleteAuthSession(b64ID)
		return ErrAuthSessionExpired
	}
	return nil
}

func (am *authManager) CreateSession() (string, error) {
	id := uuid.New().String()
	futureDate := time.Now().AddDate(0, 6, 0) // new sessions expire after 6 months
	return id, am.db.CreateAuthSession(base64Hash(id), futureDate)
}

func (am *authManager) DeleteSession(id string) error {
	return am.db.DeleteAuthSession(base64Hash(id))
}

// this function exists only for consistency with auth operations.
// THIS MAY BE REMOVED LATER WITHOUT A CHANGE IN A MAJOR VERSION!
// DO NOT USE PUBLICLY
func (am *authManager) ClearSessions() error {
	return am.db.ClearAuthSessions()
}

func (am *authManager) PruneSessions() error {
	timeNow := time.Now()
	sessions, err := am.db.GetAuthSessions()
	if err != nil {
		return err
	}
	for _, v := range sessions {
		if timeNow.After(v.Expiry) {
			if err := am.db.DeleteAuthSession(v.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// This should be secure as it uses rand and rand.Reader, so this should be safe for password generation.
func generateRandomString(charset string, count int) string {
	var slug []byte
	charsetLen := len(charset)
	for range count {
		loc, err := rand.Int(rand.Reader, big.NewInt(int64(charsetLen)))
		// need to handle error because loc is a pointer instead of a value
		if err != nil {
			logger.Warn(fmt.Sprintf("rand.Int failed to generate, assuming 0: %v", err))
			loc = big.NewInt(0)
		}
		slug = append(slug, charset[int(loc.Int64())])
	}
	return string(slug)
}

func base64Hash(s string) string {
	hash := sha256.Sum256([]byte(s))
	return base64.StdEncoding.EncodeToString(hash[:])
}

type Domain struct {
	Domain   string
	Redirect string
}
type Link struct {
	ID         int
	Domain     string
	Slug       string
	LongURL    string
	UsageCount int
	UsageLimit int
	Expiry     time.Time
}
type AuthSession struct {
	ID     string
	Expiry time.Time
}

type ShortyDB struct{ db *sql.DB }

// NewShortyDB creates a new ShortyDB sqlite database.
func NewShortyDB(dbPath string) (*ShortyDB, error) {
	var db *sql.DB
	var err error
	var schemaVer int
	execIfNoErr := func(query string) {
		if err == nil {
			_, err = db.Exec(query)
		}
	}

	db, err = sql.Open("sqlite3", "file:"+dbPath+"?_pragma=foreign_keys(true)")
	if err != nil {
		return nil, err
	}

	err = db.QueryRow("PRAGMA user_version").Scan(&schemaVer)
	if err != nil {
		return nil, err
	}
	if schemaVer == 0 {
		execIfNoErr("PRAGMA user_version = 1")
	} else if schemaVer > 1 {
		return nil, fmt.Errorf("database schema version %v greater than 1", schemaVer)
	}

	execIfNoErr(`CREATE TABLE IF NOT EXISTS Domains (
		domain TEXT NOT NULL UNIQUE PRIMARY KEY,
		redirect TEXT
	) STRICT`)
	// the primary key is automatically set if it is omitted
	execIfNoErr(`CREATE TABLE IF NOT EXISTS Links (
		id INTEGER PRIMARY KEY,
		domain TEXT NOT NULL,
		slug TEXT NOT NULL,
		longurl TEXT NOT NULL,
		usage_count INTEGER NOT NULL DEFAULT 0,
		usage_limit INTEGER NOT NULL DEFAULT 0,
		expiry TEXT NOT NULL DEFAULT '0001-01-01 00:00:00',
		FOREIGN KEY(domain)
			REFERENCES Domains (domain)
			ON DELETE CASCADE
	) STRICT`)
	execIfNoErr(`CREATE TABLE IF NOT EXISTS AuthSessions (
		id TEXT NOT NULL UNIQUE PRIMARY KEY,
		expiry TEXT NOT NULL
	) STRICT`)

	if err != nil {
		return nil, err
	}
	return &ShortyDB{db}, nil
}

func (db *ShortyDB) GetDomains() (domains []Domain, err error) {
	rows, err := db.db.Query("SELECT domain, redirect FROM Domains")
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		row := Domain{}
		if err = rows.Scan(&row.Domain, &row.Redirect); err != nil {
			return
		}
		domains = append(domains, row)
	}
	err = rows.Err()
	return
}

func (db *ShortyDB) GetLinks() (links []Link, err error) {
	rows, err := db.db.Query("SELECT id, domain, slug, longurl, usage_count, usage_limit, expiry FROM Links")
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		row := Link{}
		if err = rows.Scan(&row.ID, &row.Domain, &row.Slug, &row.LongURL, &row.UsageCount, &row.UsageLimit, &row.Expiry); err != nil {
			return
		}
		links = append(links, row)
	}
	err = rows.Err()
	return
}

func (db *ShortyDB) GetDomain(domain string) (out Domain, err error) {
	row := db.db.QueryRow("SELECT domain, redirect FROM Domains WHERE domain = ?", domain)
	err = row.Scan(&out.Domain, &out.Redirect)
	return
}

func (db *ShortyDB) CreateDomain(domain, redirect string) error {
	// seems to be the easiest/most "standardized" way to check for this?
	if _, err := db.GetDomain(domain); err != sql.ErrNoRows {
		return errors.New("domain already exists")
	}
	_, err := db.db.Exec("INSERT INTO Domains (domain, redirect) VALUES (?, ?)", domain, redirect)
	return err
}

func (db *ShortyDB) SetDomainRedirect(domain, redirect string) error {
	return execMustAffectRows("UPDATE Domains SET redirect = ? WHERE domain = ?", redirect, domain)
}

func (db *ShortyDB) DeleteDomain(domain string) error {
	return execMustAffectRows("DELETE FROM Domains WHERE domain = ?", domain)
}

func (db *ShortyDB) GetLinkByID(id int) (link Link, err error) {
	row := db.db.QueryRow("SELECT id, domain, slug, longurl, usage_count, usage_limit, expiry FROM Links WHERE id = ?", id)
	err = row.Scan(&link.ID, &link.Domain, &link.Slug, &link.LongURL, &link.UsageCount, &link.UsageLimit, &link.Expiry)
	return
}

func (db *ShortyDB) GetLinkByData(domain string, slug string) (link Link, err error) {
	row := db.db.QueryRow("SELECT id, domain, slug, longurl, usage_count, usage_limit, expiry FROM Links WHERE domain = ? AND slug = ?", domain, slug)
	err = row.Scan(&link.ID, &link.Domain, &link.Slug, &link.LongURL, &link.UsageCount, &link.UsageLimit, &link.Expiry)
	return
}

// using a struct here because some fields are optional when creating and use zero values (ex: Expiry)
func (db *ShortyDB) CreateLink(link Link) error {
	if _, err := db.GetDomain(link.Domain); err == sql.ErrNoRows {
		return fmt.Errorf("domain does not exist: %v", link.Domain)
	}
	if _, err := db.GetLinkByData(link.Domain, link.Slug); err == nil {
		return fmt.Errorf("slug already exists: %v", link.Slug)
	}
	_, err := db.db.Exec(
		"INSERT INTO Links (domain, slug, longurl, usage_limit, expiry) VALUES (?, ?, ?, ?, ?)",
		link.Domain,
		link.Slug,
		link.LongURL,
		link.UsageLimit,
		link.Expiry.Format(time.DateTime),
	)
	return err
}

func (db *ShortyDB) IncrementLinkUsage(id int) error {
	return execMustAffectRows("UPDATE Links SET usage_count = usage_count + 1 WHERE id = ?", id)
}

func (db *ShortyDB) SetLinkExpiry(id int, expiry time.Time) error {
	return execMustAffectRows("UPDATE Links SET expiry = ? WHERE id = ?", expiry.Format(time.DateTime), id)
}

func (db *ShortyDB) SetLinkUsageLimit(id int, limit int) error {
	if limit < -1 {
		return fmt.Errorf("usage limit %v less than -1", limit)
	}
	return execMustAffectRows("UPDATE Links SET usage_limit = ? WHERE id = ?", limit, id)
}

func (db *ShortyDB) DeleteLink(id int) error {
	return execMustAffectRows("DELETE FROM Links WHERE id = ?", id)
}

func (db *ShortyDB) GetAuthSessions() (sessions []AuthSession, err error) {
	rows, err := db.db.Query("SELECT id, expiry FROM AuthSessions")
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		row := AuthSession{}
		if err = rows.Scan(&row.ID, &row.Expiry); err != nil {
			return
		}
		sessions = append(sessions, row)
	}
	err = rows.Err()
	return
}

func (db *ShortyDB) GetAuthSession(id string) (session AuthSession, err error) {
	row := db.db.QueryRow("SELECT id, expiry FROM AuthSessions WHERE id = ?", id)
	err = row.Scan(&session.ID, &session.Expiry)
	return
}

func (db *ShortyDB) CreateAuthSession(id string, expiry time.Time) error {
	_, err := db.db.Exec("INSERT INTO AuthSessions (id, expiry) VALUES (?, ?)", id, expiry.Format(time.DateTime))
	return err
}

func (db *ShortyDB) DeleteAuthSession(id string) error {
	return execMustAffectRows("DELETE FROM AuthSessions WHERE id = ?", id)
}

func (db *ShortyDB) ClearAuthSessions() error {
	_, err := db.db.Exec("DELETE FROM AuthSessions")
	return err
}

func execMustAffectRows(query string, args ...any) error {
	result, err := db.db.Exec(query, args...)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return errors.New("item was not found when editing database")
	}
	return nil
}

func convertDomain(domain string) (string, error) {
	lowerDomain := strings.ToLower(domain)
	splitDomain := strings.Split(lowerDomain, ":")
	if len(splitDomain) < 1 || len(splitDomain) > 2 {
		return "", fmt.Errorf("domain has invalid number of parts: %v", len(splitDomain))
	}

	normalizedDomain, err := idna.Registration.ToASCII(splitDomain[0])
	if err != nil {
		return "", err
	}
	if len(splitDomain) == 2 {
		port, err := strconv.ParseInt(splitDomain[1], 10, 64)
		if err != nil {
			return "", err
		}
		if port < 0 || port > 65535 {
			return "", fmt.Errorf("invalid port number: %v", port)
		}
		normalizedDomain += ":" + splitDomain[1]
	}
	return normalizedDomain, nil
}

func isValidLink(link string) error {
	parsed, err := url.ParseRequestURI(link)
	if err != nil {
		return err
	}
	if parsed.Host == "" {
		return fmt.Errorf("not a valid URL: %v", link)
	}
	return nil
}

func getClientIP(r *http.Request) string {
	clientIP := r.RemoteAddr
	if strings.ContainsRune(clientIP, ':') {
		clientIP = clientIP[:strings.LastIndex(clientIP, ":")]
	}
	if r.Header.Get("X-Forwarded-For") != "" {
		clientIP = r.Header.Get("X-Forwarded-For")

		// caddy will put real client IP to the left of a comma if using cloudflare
		// ("clientip, cloudflareorproxyip")
		if strings.ContainsRune(clientIP, ',') {
			clientIP = clientIP[:strings.LastIndex(clientIP, ",")]
		}
	}
	return clientIP
}

// required for cookie domain
func getHostNoPort(host string) string {
	if strings.ContainsRune(host, ':') {
		host = host[:strings.LastIndex(host, ":")]
	}
	return host
}

func writeHTTP500(w http.ResponseWriter) {
	w.WriteHeader(500)
	io.WriteString(w, "Internal Server Error!!")
}

// pointer to Domain used so that it doesn't have to be declared on each error in this function
func actionCreateDomain(domain, redirect string) (*Domain, error) {
	formattedDomain, err := convertDomain(domain)
	if err != nil {
		return nil, fmt.Errorf("error when parsing domain: %w", err)
	}
	if redirect != "" {
		if err := isValidLink(redirect); err != nil {
			return nil, err
		}
	}
	domainObj := Domain{
		Domain:   formattedDomain,
		Redirect: redirect,
	}
	return &domainObj, db.CreateDomain(formattedDomain, redirect)
}

func actionSetDomainRedirect(domain, redirect string) error {
	if redirect != "" {
		if err := isValidLink(redirect); err != nil {
			return err
		}
	}
	return db.SetDomainRedirect(domain, redirect)
}

// pointer to Link used so that it doesn't have to be declared on each error in this function
func actionCreateLink(domain, slug, longurl, usagelimit, expiry string) (*Link, error) {
	// for this function, it is considered that the domain exists and there is no existing slug
	// those checks are done in the database method
	// errors for those will be sent from the database method instead of queries here

	// expiry will always have to be in UTC due to go's conversion

	var linkObj Link

	linkObj.Domain = domain

	if slug == "" {
		attempts := 0
		for {
			slug = generateRandomString(slugCharset, 5)
			if _, err := db.GetLinkByData(domain, slug); err == sql.ErrNoRows {
				break
			}
			attempts++
			if attempts > 100_000 {
				return nil, errors.New("cannot generate random slug, try setting one manually")
			}
		}
	} else {
		if strings.ContainsRune(slug, '/') || strings.ContainsRune(slug, '?') || strings.ContainsRune(slug, '&') {
			return nil, fmt.Errorf("slug %v contains path elements", slug)
		}
		if slices.Contains(restrictedSlugs, slug) {
			return nil, fmt.Errorf("%v is a restricted slug, please choose another one", slug)
		}
		slug = url.PathEscape(slug)
	}
	linkObj.Slug = slug

	if err := isValidLink(longurl); err != nil {
		return nil, fmt.Errorf("invalid link: %w", err)
	}
	linkObj.LongURL = longurl

	if usagelimit != "" {
		usageInt64, err := strconv.ParseInt(usagelimit, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("could not parse usage limit: %w", err)
		}
		if usageInt64 < -1 {
			return nil, errors.New("usage limit is less than -1")
		}
		linkObj.UsageLimit = int(usageInt64)
	}

	if expiry != "" {
		date, err := time.Parse(jsDateTimeFormat, expiry)
		if err != nil {
			return nil, fmt.Errorf("expiry is not valid: %w", err)
		}
		linkObj.Expiry = date
	}

	return &linkObj, db.CreateLink(linkObj)
}

func actionUpdateLink(id, expiry, limit string) error {
	idInt64, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return fmt.Errorf("could not parse link id: %w", err)
	}
	idInt := int(idInt64)

	if expiry == "" && limit == "" {
		return fmt.Errorf("nothing to update for link id %v", id)
	}

	if expiry != "" {
		expiryTime, err := time.Parse(jsDateTimeFormat, expiry)
		if err != nil {
			return fmt.Errorf("could not parse new expiry: %w", err)
		}
		err = db.SetLinkExpiry(idInt, expiryTime)
		if err != nil {
			return fmt.Errorf("failed to update link expiry: %w", err)
		}
	}

	if limit != "" {
		limitInt64, err := strconv.ParseInt(limit, 10, 64)
		if err != nil {
			return fmt.Errorf("could not parse new usage limit: %w", err)
		}
		err = db.SetLinkUsageLimit(idInt, int(limitInt64))
		if err != nil {
			return fmt.Errorf("failed to update link usage limit: %w", err)
		}
	}

	return nil
}

func actionDeleteLinkDate(id string) error {
	idInt64, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return fmt.Errorf("could not parse link id: %w", err)
	}
	return db.SetLinkExpiry(int(idInt64), time.Time{})
}

func actionDeleteLink(id string) error {
	idInt64, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return fmt.Errorf("could not parse link id: %w", err)
	}
	return db.DeleteLink(int(idInt64))
}

// This action handles setting and removing cookies.
// It also adds to the ratelimiter if the password is incorrect.
// (this is done because false is returned if there is a database error; not fault of client)
// It DOES NOT redirect the client, that is out of scope
//
// Returns true if login succeeded, or false if it didn't.
// Errors are not returned as they will not be displayed to the client
func actionLogin(w http.ResponseWriter, r *http.Request, password string) bool {
	if !auth.ValidatePassword(password) {
		auth.IncrementRateLimit(getClientIP(r))
		return false
	}

	session, err := auth.CreateSession()
	if err != nil {
		logger.Error(fmt.Sprintf("Failed to create a session for login: %v", err))
		return false
	}
	// removing cookies is not needed as this *should* override the existing cookie
	sessionCookie := http.Cookie{
		Name:     "shorty-auth-session",
		Domain:   getHostNoPort(r.Host),
		Path:     "/",
		Value:    session,
		Expires:  time.Now().AddDate(0, 6, 0),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
	http.SetCookie(w, &sessionCookie)
	return true
}

// Logs a message to console with a prepended hostname; also prepends IP address if IP logging is enabled
func logIPAccess(m string, r *http.Request) {
	logString := fmt.Sprintf("(%v)", r.Host)
	if config.LogIp {
		logString += fmt.Sprintf(" [%v]", getClientIP(r))
	}
	logger.Info(fmt.Sprintf("%v: %v", logString, m))
}

func handleAdminGet(w http.ResponseWriter, r *http.Request) {
	var action, output string
	sendJSONError := func(err error) {
		jsonErrBytes, marshalErr := json.Marshal(err.Error()) // needs to be escaped, otherwise the error might make the JSON response not valid
		if marshalErr != nil {
			logger.Error(fmt.Sprintf("Error when marshalling JSON string: %v", marshalErr))
			writeHTTP500(w)
			return
		}
		logger.Error(fmt.Sprintf("Error when handling GET action %v: %v", action, err))
		w.WriteHeader(400)
		io.WriteString(w, fmt.Sprintf(`{"Error": %v}`, string(jsonErrBytes)))
	}

	err := r.ParseForm()
	if err != nil {
		logger.Error(fmt.Sprintf("Error when parsing admin GET form: %v", err))
		writeHTTP500(w)
		return
	}

	jsonMode := r.Form.Has("json")

	if !r.Context().Value("authenticated").(bool) {
		logIPAccess("unauthed attempt of admin panel GET access", r)
		w.WriteHeader(401)
		if jsonMode {
			io.WriteString(w, `{"Error": "Unauthenticated"}`)
			return
		}
		io.WriteString(w, htmlLogin)
		return
	}

	if !jsonMode {
		(&templateAdminData{}).WriteTemplate(w)
		return
	}

	action = r.Form.Get("action")
	switch action {
	case "get-domains":
		domains, err := db.GetDomains()
		if err != nil {
			sendJSONError(err)
			return
		}
		outstr, err := json.Marshal(domains)
		if err != nil {
			sendJSONError(err)
			return
		}
		output = string(outstr)
	case "get-links":
		links, err := db.GetLinks()
		if err != nil {
			sendJSONError(err)
			return
		}
		outstr, err := json.Marshal(links)
		if err != nil {
			sendJSONError(err)
			return
		}
		output = string(outstr)
	default:
		if action == "" {
			sendJSONError(errors.New("no action given"))
		} else {
			sendJSONError(errors.New("invalid action given"))
		}
		return
	}
	io.WriteString(w, output)
}

func handleAdminPost(w http.ResponseWriter, r *http.Request) {
	err := r.ParseForm()
	if err != nil {
		logger.Error(fmt.Sprintf("Error when parsing admin POST form: %v", err))
		writeHTTP500(w)
		return
	}

	clientPath := r.URL.EscapedPath()
	jsonMode := r.Form.Has("json")
	action := r.Form.Get("action")
	adminPage := &templateAdminData{}
	logoutClient := false
	var jsonObject any // this must be marshal-able otherwise http500

	if action == "login" {
		password := r.Form.Get("password")
		if actionLogin(w, r, password) {
			logIPAccess("successfully logged in", r)
		} else {
			logIPAccess("failed to login", r)
		}
		// redirecting to admin panel/login without form resubmission enabled
		// this is okay here because there will be no notices for the user
		http.Redirect(w, r, clientPath, 303)
		return
	}

	if !r.Context().Value("authenticated").(bool) {
		logIPAccess("unauthed attempt of admin panel POST access", r)
		if jsonMode {
			w.WriteHeader(401)
			io.WriteString(w, `{"Error": "Unauthenticated"}`)
			return
		}
		// redirecting instead of 401 so that form cannot be resubmitted
		http.Redirect(w, r, clientPath, 303)
		return
	}

	switch action {
	case "change-password":
		password := r.Form.Get("password")
		err := auth.ChangePassword(password)
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when changing password: %v", err)
			break
		}
		logger.Info("Changed password for login")
		fallthrough

	case "logout-all":
		err := auth.ClearSessions()
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when logging out all sessions: %v", err)
			break
		}
		logger.Info("Logged out all sessions")
		logoutClient = true

	case "logout":
		idCookies := r.CookiesNamed("shorty-auth-session")
		if len(idCookies) == 0 {
			adminPage.NoticeError = "Error when logging out: could not find session cookie (are you using this over the API???)"
			break
		}
		id := idCookies[0].Value
		err := auth.DeleteSession(id)
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when logging out: %v", err)
			break
		}
		logIPAccess("logged out session", r)
		logoutClient = true

	case "new-domain":
		var err error
		domain, redirect := r.Form.Get("domain"), r.Form.Get("redirect")
		jsonObject, err = actionCreateDomain(domain, redirect)
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when adding domain: %v", err)
			break
		}
		if redirect != "" {
			adminPage.NoticeCreate = fmt.Sprintf("Added domain %v with redirect %v", domain, redirect)
		} else {
			adminPage.NoticeCreate = fmt.Sprintf("Added domain %v with no redirect", domain)
		}

	case "update-domain":
		domain, redirect := r.Form.Get("domain"), r.Form.Get("redirect")
		err := actionSetDomainRedirect(domain, redirect)
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when changing domain redirect for %v: %v", domain, err)
			break
		}
		if redirect != "" {
			adminPage.NoticeInfo = fmt.Sprintf("Updated domain redirect for %v to %v", domain, redirect)
		} else {
			adminPage.NoticeInfo = fmt.Sprintf("Removed redirect for domain %v", domain)
		}

	case "delete-domain":
		domain := r.Form.Get("domain")
		err := db.DeleteDomain(domain)
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when deleting domain %v: %v", domain, err)
			break
		}
		adminPage.NoticeInfo = fmt.Sprintf("Deleted domain %v", domain)

	case "new-link":
		var (
			err        error
			domain     = r.Form.Get("domain")
			slug       = r.Form.Get("slug")
			longurl    = r.Form.Get("url")
			usagelimit = r.Form.Get("usagelimit")
			expiry     = r.Form.Get("expiry")
		)
		jsonObject, err = actionCreateLink(domain, slug, longurl, usagelimit, expiry)
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when creating link on domain %v: %v", domain, err)
			break
		}
		adminPage.NoticeCreate = fmt.Sprintf("Created link on domain %v", domain)

	case "update-link":
		var (
			id     = r.Form.Get("linkid")
			expiry = r.Form.Get("expiry")
			limit  = r.Form.Get("usagelimit")
		)
		err := actionUpdateLink(id, expiry, limit)
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when updating link %v: %v", id, err)
			break
		}
		adminPage.NoticeInfo = fmt.Sprintf("Updated link %v", id)

	case "delete-link-date":
		id := r.Form.Get("linkid")
		err := actionDeleteLinkDate(id)
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when deleting expiry for link %v: %v", id, err)
			break
		}
		adminPage.NoticeInfo = fmt.Sprintf("Removed expiry for link %v", id)

	case "delete-link":
		id := r.Form.Get("linkid")
		err := actionDeleteLink(id)
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when deleting link %v: %v", id, err)
			break
		}
		adminPage.NoticeInfo = fmt.Sprintf("Deleted link %v", id)

	default:
		if action == "" {
			adminPage.NoticeError = "No action given!"
		} else {
			adminPage.NoticeError = fmt.Sprintf("Invalid action given: %v", action)
		}
	}

	if logoutClient {
		// cookie deletion is handled on next GET request, although with a rate limit increment
		http.Redirect(w, r, clientPath, 303)
		return
	}

	if adminPage.NoticeError != "" {
		w.WriteHeader(400)
		logger.Error(fmt.Sprintf("Error when handling admin action %v: %v", action, adminPage.NoticeError))
	} else if adminPage.NoticeCreate != "" {
		w.WriteHeader(201)
		logger.Info(fmt.Sprintf("admin action %v [created]: %v", action, adminPage.NoticeCreate))
	} else if adminPage.NoticeInfo != "" {
		logger.Info(fmt.Sprintf("admin action %v: %v", action, adminPage.NoticeInfo))
	}

	if jsonMode {
		if adminPage.NoticeError != "" {
			jsonErrBytes, marshalErr := json.Marshal(adminPage.NoticeError) // needs to be escaped, otherwise the error might make the JSON response not valid
			if marshalErr != nil {
				logger.Error(fmt.Sprintf("Error when marshalling JSON string: %v", marshalErr))
				writeHTTP500(w)
				return
			}
			fmt.Fprintf(w, `{"Error": %v}`, string(jsonErrBytes))
			return
		}
		if jsonObject != nil {
			objString, err := json.Marshal(jsonObject)
			if err != nil {
				errString := fmt.Sprintf("Failed to create JSON object for action %v (action still succeeded): %v", action, err)
				logger.Warn(errString)
				io.WriteString(w, errString)
			}
			w.Write(objString)
		}
	} else {
		// there is no way to send a page to the client without allowing refresh form resubmission
		// possible with storing state keys and changing template based on that, but that's too complex
		adminPage.WriteTemplate(w)
	}
}

func handleShortUrl(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	sendError := func(err error) {
		writeHTTP500(w)
		logger.Error(fmt.Sprintf("Error when accessing link %v/%v: %v", r.Host, slug, err))
	}

	link, err := db.GetLinkByData(r.Host, slug)
	if err != nil {
		if err == sql.ErrNoRows {
			w.WriteHeader(404)
			io.WriteString(w, html404)
			return
		}
		sendError(err)
		return
	}

	if link.UsageCount < link.UsageLimit || link.UsageLimit == 0 {
		// no need to convert timezones, go does that automatically
		// (this doesn't really matter because shorty only uses UTC)
		if time.Now().Before(link.Expiry) || link.Expiry.IsZero() {
			if err := db.IncrementLinkUsage(link.ID); err != nil {
				sendError(err)
				return
			}
			http.Redirect(w, r, link.LongURL, 302)
			return
		}
	}

	w.WriteHeader(404)
	io.WriteString(w, html404)
}

func handleRootPath(w http.ResponseWriter, r *http.Request) {
	domain, err := db.GetDomain(r.Host)
	if err == sql.ErrNoRows {
		w.WriteHeader(404)
		io.WriteString(w, html404)
		return
	}

	if domain.Redirect != "" {
		http.Redirect(w, r, domain.Redirect, 302)
	} else {
		w.WriteHeader(404)
		io.WriteString(w, html404)
	}
}

// this is a very simple middleware because this doesn't really fit into any other middleware
func parseFormMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := r.ParseForm()
		if err != nil {
			logger.Error(fmt.Sprintf("Failed to parse HTTP form: %v", err))
			writeHTTP500(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func logRequestMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.Form.Get("action")
		jsonMode := r.Form.Get("json")

		logString := fmt.Sprintf("%v %v%v", r.Method, r.Host, r.URL.EscapedPath())
		if action != "" {
			logString += fmt.Sprintf(" ?%v", action)
		}
		if jsonMode != "" {
			logString += " JSON"
		}
		if config.LogIp {
			clientIP := getClientIP(r)
			logString += fmt.Sprintf(" [%v]", clientIP)
		}
		logger.Info(logString)
		next.ServeHTTP(w, r)
	})
}

func applyAuthHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", `frame-ancestors 'none'`)
		next.ServeHTTP(w, r)
	})
}

func rateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clientIP := getClientIP(r)
		jsonMode := r.Form.Has("json")

		if auth.CheckRateLimit(clientIP) {
			logIPAccess("rate limited client", r)
			w.WriteHeader(429)
			if jsonMode {
				io.WriteString(w, `{"Error": "Too many requests"}`)
			} else {
				io.WriteString(w, "Too many requests!!!")
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

// this cannot deny requests because the routes also have unauthenticated actions
func authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, password, basicAuthOk := r.BasicAuth()
		cookies := r.CookiesNamed("shorty-auth-session")
		authenticated := false

		if config.NoAuth {
			authenticated = true
		} else if basicAuthOk && auth.ValidatePassword(password) {
			authenticated = true
		} else if len(cookies) > 0 {
			session := cookies[0].Value
			if len(session) > 0 {
				err := auth.ValidateSession(session)
				switch err {
				case nil:
					authenticated = true
				case ErrAuthSessionExpired:
					fallthrough
				case sql.ErrNoRows:
					expiredCookie := http.Cookie{
						Name:    "shorty-auth-session",
						Domain:  getHostNoPort(r.Host),
						Path:    "/",
						Expires: time.Time{},
						MaxAge:  -1,
					}
					http.SetCookie(w, &expiredCookie)
				default:
					logger.Error(fmt.Sprintf("Error when checking session auth token: %v", err))
				}
			}
		}

		if !authenticated && (basicAuthOk || len(cookies) > 0) && !config.NoAuth {
			auth.IncrementRateLimit(getClientIP(r))
		}

		r = r.WithContext(context.WithValue(r.Context(), "authenticated", authenticated))
		next.ServeHTTP(w, r)
	})
}

func main() {
	if val, ok := os.LookupEnv("SHORTY_DATA_DIR"); ok {
		config.DataDir = filepath.Clean(val)
	}
	if val, ok := os.LookupEnv("SHORTY_LOG_IP"); ok {
		iplog, err := strconv.ParseBool(val)
		if err != nil {
			fmt.Printf("WARN: environment variable SHORTY_LOG_IP was not able to be parsed, assuming it is set to true\nerror: %v\n", err)
		} else {
			config.LogIp = iplog
		}
	}
	if val, ok := os.LookupEnv("SHORTY_PORT"); ok {
		portInt64, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			fmt.Printf("WARN: environment variable SHORTY_PORT was not able to be parsed, assuming it is set to 7291\nerror: %v\n", err)
		} else if portInt64 < 1 || portInt64 > 65535 {
			fmt.Println("Error when using SHORTY_PORT: port is not a valid port number")
			os.Exit(1)
		} else {
			config.Port = int(portInt64)
		}
	}
	if val, ok := os.LookupEnv("SHORTY_NOAUTH"); ok {
		noauth, err := strconv.ParseBool(val)
		if err != nil {
			fmt.Printf("WARN: environment variable SHORTY_LOG_IP was not able to be parsed, assuming it is set to true\nerror: %v\n", err)
		} else {
			config.NoAuth = noauth
			if noauth {
				fmt.Println("SHORTY_NOAUTH is enabled, make sure you have protected all domain endpoints!!")
			}
		}
	}

	err := os.MkdirAll(config.DataDir, 0755)
	if err != nil {
		// this must exit the program because the database will not be persistent
		fmt.Printf("Error when making data directory: %v\n", err)
		os.Exit(1)
	}

	db, err = NewShortyDB(config.DataDir + "/shorty.db")
	if err != nil {
		fmt.Printf("Error when setting up database: %v\n", err)
		os.Exit(1)
	}

	auth, err = newAuthManager(config.DataDir+"/password.key", db)
	if err == argon2id.ErrIncompatibleVersion || err == argon2id.ErrIncompatibleVariant || err == argon2id.ErrInvalidHash {
		fmt.Printf("Error when setting up authmanager\nThe password hash could not be read, you may have to delete %v/password.key\nError: %v\n", config.DataDir, err)
		os.Exit(1)
	}
	if err != nil {
		fmt.Printf("Error when setting up authmanager: %v\n", err)
		os.Exit(1)
	}
	if err := auth.PruneSessions(); err != nil {
		fmt.Printf("Could not prune authmanager sessions: %v\n", err)
	}

	logfile, err := os.OpenFile(
		filepath.Join(config.DataDir, "shorty.log"),
		os.O_WRONLY|os.O_CREATE|os.O_APPEND,
		0644,
	)
	if err != nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
		logger.Warn(fmt.Sprintf("Could not make %v/shorty.log, only logging to console, error: %v", config.DataDir, err))
	} else {
		logger = slog.New(slog.NewMultiHandler(
			slog.NewTextHandler(os.Stderr, nil),
			slog.NewTextHandler(logfile, nil)))
	}

	logger.Info("started shorty " + shortyVersion)
	logger.Info(fmt.Sprintf("using config %+v", config))

	mux := http.NewServeMux()
	authStack := func(next http.HandlerFunc) http.Handler {
		return applyAuthHeadersMiddleware(rateLimitMiddleware(authMiddleware(http.HandlerFunc(next))))
	}

	mux.Handle("GET /admin", authStack(handleAdminGet))
	mux.Handle("POST /admin", authStack(handleAdminPost))
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	})
	mux.HandleFunc("GET /{slug}", handleShortUrl)
	mux.HandleFunc("GET /{$}", handleRootPath)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		io.WriteString(w, html404)
	})

	muxWrapped := parseFormMiddleware(logRequestMiddleware(mux))
	logger.Error(fmt.Sprint(http.ListenAndServe(fmt.Sprintf(":%v", config.Port), muxWrapped)))
}
