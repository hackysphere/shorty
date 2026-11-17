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
)

// TODO: maybe merge the version with the config struct??
var shortyVersion = func() string { i, _ := debug.ReadBuildInfo(); return i.Main.Version }()
var config = struct {
	DataDir string
	LogIp   bool
}{"data", true}
var logger *slog.Logger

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

var db *ShortyDB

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

type ShortyDB struct{ db *sql.DB } // FIXME: add methods: {Create, Get}Link {Set, Delete}{Domain, Link}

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

func (d *ShortyDB) GetDomains() (result []Domain, err error) {
	rows, err := d.db.Query("SELECT domain, redirect FROM Domains")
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

func (d *ShortyDB) GetLinks() (result []Link, err error) {
	rows, err := d.db.Query("SELECT id, domain, slug, longurl, usage_count, usage_limit, expiry FROM Links")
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
	// TODO: validate domain
	// - no schemes
	// - ports are valid
	// - maybe only allow punycode?
	domain := strings.ToLower(d.Domain)

	_, err := db.GetDomain(domain) // seems to be the easiest/most "standardized" way to check for this?
	if err != sql.ErrNoRows {
		return errors.New("domain already exists")
	}

	if d.Redirect != "" {
		redirect, err := url.ParseRequestURI(d.Redirect)
		if err != nil {
			return err
		}
		if redirect.Host == "" {
			return errors.New("redirect is not a valid URL")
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

	// first check if json or form
	// then get action
	// then get keys
	// then go through the switcher
	// then either return as adminPage or json

	adminPage := &templateAdminData{}

	err := r.ParseForm()
	if err != nil {
		w.WriteHeader(500)
		io.WriteString(w, "Internal Server Error!!")
		logger.Error("Error when parsing admin form: " + err.Error())
		return
	}

	jsonMode := r.Form.Has("json")
	if !jsonMode {
		if !r.Form.Has("action") {
			adminPage.NoticeError = "No action was given!"
			w.WriteHeader(400)
			adminPage.WriteTemplate(w)
			logIpAccess("failed to execute admin action on %v from %v", r)
			return
		}
	}

	action := r.Form.Get("action")

	switch action {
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
		action = "creating a link"
	case "new-domain":
		action = "adding a domain"
		err := db.CreateDomain(Domain{Domain: r.Form.Get("domain"), Redirect: r.Form.Get("redirect")})
		if err != nil {
			adminPage.NoticeError = "Error when adding domain: " + err.Error()
			logger.Error(adminPage.NoticeError)
			break
		}
		adminPage.NoticeCreate = "Added domain " + r.Form.Get("domain")
	case "update-domain":
		// domain
		// redirect (optional)

		// validate redirect so that it is a valid url
		action = "updating a domain"
	case "delete-domain-url":
		// domain
		action = "deleting a domain's root redirect"
	case "delete-domain":
		// domain
		action = "deleting a domain"
	case "update-link":
		// domain
		// slug
		// expiry (optional)
		// usagelimit (optional)

		// validate expiry for time.Time
		// validate usagelimit for int
		action = "updating a link's expiry"
	case "delete-link-date":
		// domain
		// slug
		action = "deleting a link's expiry"
	case "delete-link":
		// domain
		// slug
		action = "deleting a link"
	default:
		w.WriteHeader(400)
		if jsonMode {
			io.WriteString(w, "invalid action")
		} else {
			adminPage.NoticeError = "Invalid action given"
			adminPage.WriteTemplate(w)
		}
		logIpAccess("failed to execute admin action on %v from %v", r)
		return
	}

	if jsonMode {
		io.WriteString(w, action)
	} else {
		if adminPage.NoticeError != "" {
			w.WriteHeader(400)
			logIpAccess("failed to execute admin action "+action+" on %v from %v; error: "+adminPage.NoticeError, r)
		} else {
			logIpAccess("executed admin action on %v from %v", r)
		}
		adminPage.NoticeInfo = action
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
