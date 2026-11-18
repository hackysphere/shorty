# shorty 🔗
a very lightweight link shortener written in go

* [quickstart](#quickstart)
* [auth and security](#auth-and-security)
* [config](#config)
* [faq](#faq)
* [api](#api)

## features
- multiple domains
- internationalized domains
- link expiry dates
- link usage limits
- link usage tracking
- single endpoint for admin and api
- single go file
- only two go dependencies
- no javascript!

# quickstart
**remember to check [how to set this up securely](#auth-and-security)**

## with docker
`docker run -p 7291:7291 -v ./shorty:/app/data ghcr.io/hackysphere/shorty`

## with docker compose

```yaml
services:
  shorty:
    image: ghcr.io/hackysphere/shorty
    environment:
        # SHORTY_DATA_DIR: ./data/
        # SHORTY_LOG_IP: 1
    ports:
      - 7291:7291
    volumes:
      - ./shorty:/app/data
    restart: unless-stopped
```

## with binary
1. clone the repo: `git clone https://github.com/hackysphere/shorty && cd shorty`
1. compile the app: `go build .`
1. start the app: `./shorty`

# auth and security
shorty assumes that you are using a reverse proxy. **DO NOT EXPOSE shorty PUBLICLY WITHOUT ONE!!!**

tls/ssl/https is handled through your reverse proxy

auth is also handled through your reverse proxy, as the management page has no auth. to control access, set up rules in your proxy to only allow requests that use basic auth/mTLS/forward auth/etc.

here is an example for caddy using basic auth:
```caddy
example.com {
    @auth path /admin /admin/
    basic_auth @auth argon2id {
        # use `caddy hash-password -a argon2id` to make the hash
        # this example uses the password "password"
        admin $argon2id$v=19$m=65536,t=3,p=4$3QFswjaJnL1WWEqmIJ9yDg$RBsWxBm0yrzfZLsT6epQMMzG1vCWGI2lNXSS86lAy28
    }
    reverse_proxy localhost:7291
}
```

remember that depending on the way that auth is done, it can affect how the API can be used outside of the browser

(eg: if using authelia with forced 2FA, using curl with basic auth will not work, as you will need an session cookie)

# config
config is passed through environment variables
* `SHORTY_DATA_DIR`: path to directory to store log files and database (default `./data`)
* `SHORTY_LOG_IP`: whether to log IPs in log files/output (default `1` (true))
  * to disable all identifiable tracking, turn this setting off

# faq
## why is feature xyz not implemented?
this is meant to be a lightweight and simple link shortener  
this doesn't mean that feature requests are not accepted, so feel free to make an issue

## can I implement feature xyz?
open an issue first as I might not add it if it is out of scope

## where can I see the IPs of people who accessed a link?
if SHORTY_LOG_IP is not disabled, it is shown in the logs (and terminal output); it is not shown in the webui or stored anywhere else

## why make another link shortener when xyz works fine?
I wanted a more lightweight shortener than shlink that supported usage limits and SSO "support"

## alternatives?
if you want more functionality, consider checking out [shlink](https://shlink.io/)  
[chotto-url](https://chhoto.link/) is a link shortener written in rust that is also lightweight

# api
the frontend and api are both accessible from the admin page of the server `/admin`; functionality depends on the type of request (GET or POST)  
remember to use whatever auth scheme you set up when making your requests  
omitting the `?json` from urls will expect and return data as if it was the webui, which is not documented here

<!-- TODO: api routes -->

