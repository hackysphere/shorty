package main

import (
	"bytes"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"
	"golang.org/x/net/idna"
)

// TODO: maybe merge the version with the config struct??
var shortyVersion = func() string { i, _ := debug.ReadBuildInfo(); return i.Main.Version }()
var config = struct {
	DataDir string
	LogIp   bool
}{"data", true}
var logger *slog.Logger

var db *ShortyDB

//go:embed 404.html
var html404 string

//go:embed admin.tmpl
var templateAdminFile string
var templateAdmin = template.Must(
	template.
		New("templateadmin").
		Funcs(template.FuncMap{
			"CurrentUTCDateTime": func() string { return time.Now().UTC().Format(time.DateTime) },
			"ShortyVersion":      func() string { return shortyVersion },
			"ShortenURL": func(u string) string {
				// FIXME: shorten u to keep domain but remove link portion as much as needed
				return u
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
	UsageLimit int       // NOTE: 0=none, -1=disabled
	Expiry     time.Time // NOTE: check if time is set by calling Link.Expiry.IsZero()
}

type ShortyDB struct{ db *sql.DB }

// NewShortyDB creates a new DB sqlite database. filePath is the simple path to the database file
func NewShortyDB(filePath string) (*ShortyDB, error) {
	var db *sql.DB
	var err error
	var schemaVer int
	execIfNoErr := func(query string) {
		if err == nil {
			_, err = db.Exec(query)
		}
	}

	db, err = sql.Open("sqlite3", "file:"+filePath+"?_pragma=foreign_keys(true)")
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
		return nil, errors.New(fmt.Sprintf("database schema version %v greater than 1", schemaVer))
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

	if err != nil {
		return nil, err
	}
	return &ShortyDB{db}, nil
}

func (db *ShortyDB) GetDomains() (result []Domain, err error) {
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
		result = append(result, row)
	}
	err = rows.Err()
	return
}

func (db *ShortyDB) GetLinks() (result []Link, err error) {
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
		result = append(result, row)
	}
	err = rows.Err()
	return
}

func (db *ShortyDB) CreateDomain(d Domain) error {
	domain, err := convertDomain(d.Domain)
	if err != nil {
		return errors.New("invalid domain")
	}

	// seems to be the easiest/most "standardized" way to check for this?
	if _, err := db.GetDomain(domain); err != sql.ErrNoRows {
		return errors.New("domain already exists")
	}

	if d.Redirect != "" {
		if err := isValidLink(d.Redirect); err != nil {
			return err
		}
	}

	_, err = db.db.Exec("INSERT INTO Domains (domain, redirect) VALUES (?, ?)", domain, d.Redirect)
	return err
}

func (db *ShortyDB) GetDomain(domain string) (out Domain, err error) {
	row := db.db.QueryRow("SELECT domain, redirect FROM Domains WHERE domain = ?", domain)
	err = row.Scan(&out.Domain, &out.Redirect)
	return
}

func (db *ShortyDB) SetDomainRedirect(domain string, redirect string) error {
	if redirect != "" {
		if err := isValidLink(redirect); err != nil {
			return err
		}
	}
	return execMustAffectRows("UPDATE Domains SET redirect = ? WHERE domain = ?", redirect, domain)
}

func (db *ShortyDB) DeleteDomain(domain string) error {
	return execMustAffectRows("DELETE FROM Domains WHERE domain = ?", domain)
}

func convertDomain(domain string) (string, error) {
	lowerDomain := strings.ToLower(domain)
	splitDomain := strings.Split(lowerDomain, ":")
	if len(splitDomain) < 1 || len(splitDomain) > 2 {
		return "", errors.New("domain has invalid number of parts")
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
			return "", errors.New("invalid port number")
		}
		normalizedDomain += ":"+splitDomain[1]
	}
	return normalizedDomain, nil
}

func isValidLink(link string) error {
	parsed, err := url.ParseRequestURI(link)
	if err != nil {
		return err
	}
	if parsed.Host == "" {
		return errors.New("link is not a valid URL")
	}
	return nil
}

func execMustAffectRows(query string, args ...any) error {
	result, err := db.db.Exec(query, args...)
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return errors.New("item was not found")
	}
	return nil
}

// Logs the IP of the request with the domain using the template string t.
// The first %v is replaced with the request host, the second is replaced with the request IP or the X-Forwarded-For header if it exists.
func logIpAccess(t string, r *http.Request) {
	if config.LogIp {
		userIp := r.RemoteAddr
		if r.Header.Get("X-Forwarded-For") != "" {
			userIp = r.Header.Get("X-Forwarded-For")
		}
		logger.Info(fmt.Sprintf(t, r.Host, userIp))
	}
}

// FIXME:
func handleAdminPost(w http.ResponseWriter, r *http.Request) {
	// FIXME: most io.WriteString errors are unhandled, so maybe handle them? or don't since you won't be able to write a 500 anyways??

	logIpAccess("got admin action on %v from %v", r)
	adminPage := &templateAdminData{}

	err := r.ParseForm()
	if err != nil {
		logger.Error(fmt.Sprintf("Error when parsing admin form: %v", err))
		w.WriteHeader(500)
		io.WriteString(w, "Internal Server Error!!")
		return
	}

	jsonMode := r.Form.Has("json")
	action := r.Form.Get("action")

	switch action {
	case "new-domain":
		domain, redirect := r.Form.Get("domain"), r.Form.Get("redirect")
		err := db.CreateDomain(Domain{Domain: domain, Redirect: redirect})
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when adding domain %v: %v", domain, err)
			break
		}
		if redirect != "" {
			adminPage.NoticeCreate = fmt.Sprintf("Added domain %v with redirect %v", domain, redirect)
		} else {
			adminPage.NoticeCreate = fmt.Sprintf("Added domain %v with no redirect", domain)
		}

	case "update-domain":
		domain, redirect := r.Form.Get("domain"), r.Form.Get("redirect")
		err := db.SetDomainRedirect(domain, redirect)
		if err != nil {
			adminPage.NoticeError = fmt.Sprintf("Error when changing domain redirect for %v: %v", domain, err)
			break
		}
		if redirect != "" {
			adminPage.NoticeInfo = fmt.Sprintf("Updated domain redirect for %v: %v", domain, redirect)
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
		// url: long url to shorten
		// domain: domain to use
		// slug (optional): short slug chosen by user
		// expiry (optional): expiry date and time in UTC chosen by user (form returns in YYYY-MM-DDTHH:MM)
		// usagelimit (optional): max usage for link

		// validate url so that it is a valid url
		// validate slug so that it is a valid url first-level path
		// validate expiry for time.Time
		// validate usagelimit for int
		adminPage.NoticeInfo = "creating a link"

	case "update-link":
		// domain
		// slug
		// expiry (optional)
		// usagelimit (optional)

		// validate expiry for time.Time
		// validate usagelimit for int
		adminPage.NoticeInfo = "updating a link's expiry"

	case "delete-link-date":
		// domain
		// slug
		adminPage.NoticeInfo = "deleting a link's expiry"

	case "delete-link":
		// domain
		// slug
		adminPage.NoticeInfo = "deleting a link"

	default:
		if action == "" {
			adminPage.NoticeError = "No action given!"
		} else {
			adminPage.NoticeError = "Invalid action given!"
		}
	}

	if adminPage.NoticeError != "" {
		w.WriteHeader(400)
		logger.Error(adminPage.NoticeError)
	}
	if adminPage.NoticeCreate != "" {
		w.WriteHeader(201)
		logger.Info(adminPage.NoticeCreate)
	}
	if adminPage.NoticeInfo != "" {
		logger.Info(adminPage.NoticeInfo)
	}

	if jsonMode {
		// FIXME: implement
	} else {
		adminPage.WriteTemplate(w)
	}
}

func handleShortUrl(w http.ResponseWriter, r *http.Request) {
	// FIXME: check if link is valid and redirect
	slug := r.PathValue("slug")
	io.WriteString(w, "link access - domain: "+r.Host+", slug: "+slug)
	logIpAccess("accessed link "+slug+" of %v from %v", r)
}

func handleRootPath(w http.ResponseWriter, r *http.Request) {
	domain, err := db.GetDomain(r.Host)
	if err == sql.ErrNoRows {
		io.WriteString(w, html404)
		logIpAccess("accessed unset domain %v from %v", r)
		return
	}

	if domain.Redirect != "" {
		http.Redirect(w, r, domain.Redirect, 302)
	} else {
		io.WriteString(w, html404)
	}
	logIpAccess("accessed root of %v from %v", r)
}

func main() {
	if dirpath, ok := os.LookupEnv("SHORTY_DATA_DIR"); ok {
		config.DataDir = filepath.Clean(dirpath)
	}
	if val, ok := os.LookupEnv("SHORTY_LOG_IP"); ok {
		iplog, err := strconv.ParseBool(val)
		if err == nil {
			fmt.Println("WARN: environment variable SHORTY_LOG_IP was not able to be parsed, assuming it is set to true")
		} else {
			config.LogIp = iplog
		}
	}

	err := os.MkdirAll(config.DataDir, 0755)
	if err != nil {
		// this must exit the program because the database will not be persistent
		fmt.Println("Error when making data directory\n", err)
		os.Exit(1)
	}

	db, err = NewShortyDB(config.DataDir + "/shorty.db")
	if err != nil {
		fmt.Println("Error when setting up database\n", err)
		os.Exit(1)
	}

	logfile, err := os.OpenFile(
		filepath.Join(config.DataDir, "shorty.log"),
		os.O_WRONLY|os.O_CREATE|os.O_APPEND,
		0644,
	)
	if err != nil {
		// adding a notice of when shorty started to make a "divider" would have no effect, because there is no persistent file to log to
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
		logger.Warn("Could not make " + config.DataDir + "/shorty.log" + ", only logging to console, error: " + err.Error())
	} else {
		logger = slog.New(slog.NewMultiHandler(
			slog.NewTextHandler(os.Stderr, nil),
			slog.NewTextHandler(logfile, nil)))
	}

	logger.Info("started shorty " + shortyVersion)
	logger.Info(fmt.Sprintf("using config %+v", config))

	http.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		(&templateAdminData{}).WriteTemplate(w)
		logIpAccess("accessed admin panel of %v from %v", r)
	})
	http.HandleFunc("POST /admin", handleAdminPost)
	http.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		logIpAccess("accessed favicon of %v from %v", r)
	})
	http.HandleFunc("GET /{slug}", handleShortUrl)
	http.HandleFunc("GET /{$}", handleRootPath)
	http.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		io.WriteString(w, html404)
		logIpAccess("accessed invalid path of %v from %v", r)
	})
	logger.Error(fmt.Sprint(http.ListenAndServe(":7291", nil)))
}
