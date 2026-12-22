# shorty 🔗
a very lightweight link shortener written in go

* [quickstart](#quickstart)
  * [with docker](#with-docker)
  * [with docker compose](#with-docker-compose)
  * [with binary](#with-binary)
* [security-related notes](#security-related-notes)
* [config](#config)
* [faq](#faq)
* [api](#api)
  * [objects](#objects)
  * [methods](#methods)

## features
- multiple domains
- internationalized domains
- link expiry dates
- link usage limits
- link usage count tracking
- single go file
- only three go dependencies (8 including indirect)
- no javascript!

# quickstart
run through the steps below for your deployment method, then check the console to see your initial login password (and change it!)  
please also read the [notes related to security](#security-related-notes)

## with docker
`docker run -p 7291:7291 -v ./shorty:/app/data ghcr.io/hackysphere/shorty:v1`

## with docker compose

```yaml
services:
  shorty:
    image: ghcr.io/hackysphere/shorty:v1
    environment:
        # SHORTY_DATA_DIR: ./data/
        # SHORTY_LOG_IP: 1
        # SHORTY_PORT: 7291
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

# security-related notes
shorty assumes that you are using a (properly set up) reverse proxy. tls is handled through your reverse proxy and X-Forwarded-For headers are trusted automatically.
**DO NOT use shorty without a reverse proxy on the public internet!!**

a rate limit of 30 invalid authentications per second per ip is enforced

# config
config is passed through environment variables
* `SHORTY_DATA_DIR`: path to directory to store log files and database (default `./data`)
* `SHORTY_LOG_IP`: whether to log IPs in log files/output (default `1` (true))
  * to disable all identifiable tracking, turn this setting off
* `SHORTY_PORT`: port to run shorty on
  * this will not change the port that docker will expose

# faq
## why is feature xyz not implemented?
this is meant to be a lightweight and simple link shortener  
this doesn't mean that feature requests are not accepted, so feel free to make an issue

## can I implement feature xyz?
open an issue first as I might not add it if it is out of scope  
the code is also written in a way that should be easy to extend if you want to fork this

## where can I see the IPs of people who accessed a link?
if SHORTY_LOG_IP is not disabled, it is shown in the log (and terminal output); it is not shown in the webui or stored anywhere else  
this is not a main feature of shorty, and it will not be extended more than it is now

## why make another link shortener when xyz works fine?
I wanted a more lightweight shortener than shlink that supported usage limits and SSO "support"

## is there a cli for this?
there is no cli for this because the api is meant to be simple and easy to use through something like curl  
if there is enough demand I might make one

## why a single file?
the goal is to make the code readable and simple enough so that it can all be in one file  
if it gets too complex or more features need to be added I will reconsider  

## why are structs like ShortyDB exported?
in case you want to change the database manually, some structs are exported

## alternatives?
if you want more functionality, consider checking out [shlink](https://shlink.io/)  
[chotto-url](https://chhoto.link/) is a link shortener written in rust that is also lightweight

# api
the frontend and api are both accessible from `/admin`; functionality depends on whether the `json` query parameter is set and the type of request (GET or POST)  
all requests will be `POST /admin?json` with additional query parameters unless specified otherwise  
all requests will also require HTTP auth with a blank username and your configured password  
if successful, the status code `200` will be sent and a blank body unless specified otherwise  
if there was an error, the status code `400` will be sent with the following body:
```json
{
  "Error": "{Error that occured during action execution}"
}
```

## objects
### Domain
```json
{
  "Domain": "example.com",
  "Redirect": "https://example.org" // this may be blank if there is no redirect set
}
```

### Link
```json
{
  "ID": 1,
  "Domain": "example.com",
  "Slug": "ABCDE", // this may be any number of characters
  "LongURL": "https://example.org", // redirect URL for this link
  "UsageCount": 0, // amount of successful uses of this link since it was created, cases when the link is "disabled" do not count towards this
  "UsageLimit": 20, // usage limit; -1: disabled, 0: unlimited
  "Expiry": "2027-01-05T15:03:00Z" // expiry in format YYYY-MM-DDTHH:MM:SSZ, if there is no expiry then 0001-01-01T00:00:00Z will be returned
}
```

## methods
### get all domains
returns an array of Domain, blank if no domains are set  
`GET /admin?json`  
query parameters:
* `action`: `get-domains`


### get all links
returns an array of Link, blank if no links are set  
`GET /admin?json`  
query parameters:
* `action`: `get-links`

### create a new domain
returns status code 201 and the Domain that was created  
query parameters:
* `action`: `new-domain`
* `domain`: domain you want to add (unicode is supported, but it will be converted to punycode, so it is better to use punycode for easier calling of other methods)
* `redirect` (optional): root redirect for the domain (must be a valid URL with a scheme)

### update a domain's redirect
query parameters:
* `action`: `update-domain`
* `domain`: domain you are editing (cannot be in unicode, must be in punycode)
* `redirect` (optional): root redirect for the domain (must be a valid URL with a scheme), leave blank to remove the redirect

### delete a domain
this will also delete all associated links  
query parameters:
* `action`: `delete-domain`
* `domain`: domain you are deleting (in punycode)

### create a link
returns status code 201 and the Link that was created  
query parameters:
* `action`: `new-link`
* `domain`: domain you are adding a link to (in punycode), must have been already created
* `url`: url that the link should redirect to
* `slug` (optional): short string after the domain (ex: ABCDE in domain.example/ABCDE), if left blank one will be generated
* `usagelimit` (optional): usage limit for the link, -1 is disabled, 0 is unlimited
* `expiry` (optional): expiry of the link in the form `YYYY-MM-DDTHH:MM` (ie: `2006-01-02T15:04`)

### update a link
at least one of the optional parameters must be specified  
query parameters:
* `action`: `update-link`
* `linkid`: ID of the link, not the slug
* `expiry` (optional): new expiry for the link in the form `YYYY-MM-DDTHH:MM`
* `usagelimit` (optional): new usage limit for the link

### remove expiry for a link
query parameters:
* `action`: `delete-link-date`
* `linkid`: ID of the link

### delete a link
* `action`: `delete-link`
* `linkid`: ID of the link
