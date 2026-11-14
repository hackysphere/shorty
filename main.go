package main

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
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
		}).
		Parse(templateAdminFile),
)

// fields must be exported so that html/template can access them
type templateAdminData struct {
	NoticeError  string
	NoticeCreate string
	NoticeInfo   string
}

func (d *templateAdminData) WriteTemplate(w io.Writer) {
	// FIXME: add domains and links when parsing
	err := templateAdmin.Execute(w, d)
	if err != nil {
		logger.Error("Error when parsing admin template: " + err.Error())
	}
}

var db *ShortyDB

type ShortyDB struct{ *sql.DB } // FIXME: add methods: {Create, Get, Set, Delete}{Domain, Link}, Get{Domains, Links} (10 methods)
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

// Creates a new DB sqlite database. filePath is the simple path to the database file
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
		usage_count INTEGER NOT NULL,
		usage_limit INTEGER,
		expiry TEXT,
		FOREIGN KEY(domain)
			REFERENCES Domains (domain)
			ON DELETE CASCADE
	) STRICT`)

	if err != nil {
		return nil, err
	}
	return &ShortyDB{db}, nil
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
	// first check if json or form
	// then get action
	// then get keys
	// then go through the switcher
	// then either return as adminPage or json

	r.ParseForm()
	jsonMode := r.Form.Has("json")
	adminPage := &templateAdminData{}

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
		action = "creating a link"
	case "new-domain":
		// domain
		// redirect (optional): root redirect url
		action = "adding a domain"
	case "update-domain":
		// domain
		// redirect (optional)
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
		adminPage.NoticeInfo = action
		adminPage.WriteTemplate(w)
	}
	logIpAccess("executed admin action on %v from %v", r)
}

func handleShortUrl(w http.ResponseWriter, r *http.Request) {
	// FIXME: check if link is valid and redirect
	slug := r.PathValue("slug")
	io.WriteString(w, "link access - domain: "+r.Host+", slug: "+slug)
	logIpAccess("accessed link "+slug+" of %v from %v", r)
}

func handleRootPath(w http.ResponseWriter, r *http.Request) {
	// FIXME: check if redirect on root, otherwise 404
	io.WriteString(w, r.Host)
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
	logfile, err := os.OpenFile(
		filepath.Join(config.DataDir, "shorty.log"),
		os.O_WRONLY|os.O_CREATE|os.O_APPEND,
		0644,
	)

	db, err = NewShortyDB(config.DataDir + "/shorty.db")
	if err != nil {
		fmt.Println("Error when setting up database\n", err)
		os.Exit(1)
	}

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
