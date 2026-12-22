// Popular sites the Home search offers while typing, as domain and name. No network calls.
export const TOP_SITES = `google.com Google
youtube.com YouTube
gmail.com Gmail
drive.google.com Google Drive
docs.google.com Google Docs
sheets.google.com Google Sheets
slides.google.com Google Slides
calendar.google.com Google Calendar
maps.google.com Google Maps
photos.google.com Google Photos
meet.google.com Google Meet
translate.google.com Google Translate
news.google.com Google News
keep.google.com Google Keep
gemini.google.com Gemini
play.google.com Google Play
console.cloud.google.com Google Cloud Console
analytics.google.com Google Analytics
search.google.com Google Search Console
fonts.google.com Google Fonts
facebook.com Facebook
instagram.com Instagram
threads.net Threads
whatsapp.com WhatsApp
web.whatsapp.com WhatsApp Web
messenger.com Messenger
x.com X Twitter
twitter.com Twitter
linkedin.com LinkedIn
reddit.com Reddit
tiktok.com TikTok
pinterest.com Pinterest
snapchat.com Snapchat
tumblr.com Tumblr
discord.com Discord
telegram.org Telegram
web.telegram.org Telegram Web
signal.org Signal
bsky.app Bluesky
mastodon.social Mastodon
quora.com Quora
medium.com Medium
substack.com Substack
wikipedia.org Wikipedia
en.wikipedia.org Wikipedia English
he.wikipedia.org Wikipedia Hebrew
wiktionary.org Wiktionary
amazon.com Amazon
amazon.ca Amazon Canada
ebay.com eBay
etsy.com Etsy
aliexpress.com AliExpress
walmart.com Walmart
target.com Target
bestbuy.com Best Buy
costco.com Costco
ikea.com IKEA
apple.com Apple
icloud.com iCloud
developer.apple.com Apple Developer
appstoreconnect.apple.com App Store Connect
microsoft.com Microsoft
outlook.com Outlook
office.com Microsoft Office
onedrive.live.com OneDrive
teams.microsoft.com Microsoft Teams
bing.com Bing
copilot.microsoft.com Copilot
azure.microsoft.com Azure
portal.azure.com Azure Portal
learn.microsoft.com Microsoft Learn
yahoo.com Yahoo
mail.yahoo.com Yahoo Mail
duckduckgo.com DuckDuckGo
proton.me Proton
mail.proton.me Proton Mail
fastmail.com Fastmail
netflix.com Netflix
primevideo.com Prime Video
disneyplus.com Disney Plus
hulu.com Hulu
max.com Max HBO
tv.apple.com Apple TV
crave.ca Crave
spotify.com Spotify
open.spotify.com Spotify Web Player
music.apple.com Apple Music
music.youtube.com YouTube Music
soundcloud.com SoundCloud
bandcamp.com Bandcamp
twitch.tv Twitch
vimeo.com Vimeo
imdb.com IMDb
letterboxd.com Letterboxd
rottentomatoes.com Rotten Tomatoes
goodreads.com Goodreads
github.com GitHub
gist.github.com GitHub Gist
gitlab.com GitLab
bitbucket.org Bitbucket
stackoverflow.com Stack Overflow
stackexchange.com Stack Exchange
superuser.com Super User
news.ycombinator.com Hacker News
lobste.rs Lobsters
dev.to DEV Community
developer.mozilla.org MDN Web Docs
npmjs.com npm
pypi.org PyPI
pkg.go.dev Go Packages
go.dev Go
crates.io Crates Rust
docs.rs Docs.rs
rust-lang.org Rust
python.org Python
nodejs.org Node.js
react.dev React
nextjs.org Next.js
svelte.dev Svelte
vuejs.org Vue
tailwindcss.com Tailwind CSS
typescriptlang.org TypeScript
docker.com Docker
hub.docker.com Docker Hub
kubernetes.io Kubernetes
vercel.com Vercel
netlify.com Netlify
cloudflare.com Cloudflare
dash.cloudflare.com Cloudflare Dashboard
aws.amazon.com AWS
console.aws.amazon.com AWS Console
digitalocean.com DigitalOcean
hetzner.com Hetzner
railway.app Railway
render.com Render
fly.io Fly.io
heroku.com Heroku
supabase.com Supabase
firebase.google.com Firebase
sentry.io Sentry
stripe.com Stripe
dashboard.stripe.com Stripe Dashboard
paypal.com PayPal
wise.com Wise
figma.com Figma
canva.com Canva
dribbble.com Dribbble
behance.net Behance
notion.so Notion
linear.app Linear
atlassian.com Atlassian
trello.com Trello
asana.com Asana
monday.com Monday
clickup.com ClickUp
miro.com Miro
slack.com Slack
app.slack.com Slack Web
zoom.us Zoom
calendly.com Calendly
dropbox.com Dropbox
box.com Box
wetransfer.com WeTransfer
1password.com 1Password
bitwarden.com Bitwarden
vault.bitwarden.com Bitwarden Vault
chatgpt.com ChatGPT
openai.com OpenAI
claude.ai Claude
anthropic.com Anthropic
console.anthropic.com Anthropic Console
perplexity.ai Perplexity
huggingface.co Hugging Face
deepl.com DeepL
grammarly.com Grammarly
cnn.com CNN
bbc.com BBC
bbc.co.uk BBC UK
nytimes.com New York Times
theguardian.com The Guardian
washingtonpost.com Washington Post
reuters.com Reuters
apnews.com AP News
bloomberg.com Bloomberg
wsj.com Wall Street Journal
ft.com Financial Times
economist.com The Economist
cbc.ca CBC
theverge.com The Verge
techcrunch.com TechCrunch
arstechnica.com Ars Technica
wired.com Wired
ynet.co.il Ynet
haaretz.co.il Haaretz
timesofisrael.com Times of Israel
espn.com ESPN
weather.com Weather
accuweather.com AccuWeather
booking.com Booking
airbnb.com Airbnb
expedia.com Expedia
tripadvisor.com Tripadvisor
google.com/flights Google Flights
skyscanner.com Skyscanner
kayak.com Kayak
uber.com Uber
doordash.com DoorDash
ubereats.com Uber Eats
yelp.com Yelp
craigslist.org Craigslist
indeed.com Indeed
glassdoor.com Glassdoor
coursera.org Coursera
udemy.com Udemy
khanacademy.org Khan Academy
duolingo.com Duolingo
archive.org Internet Archive
steampowered.com Steam
store.steampowered.com Steam Store
epicgames.com Epic Games
itch.io itch.io
roblox.com Roblox
chess.com Chess.com
lichess.org Lichess
speedtest.net Speedtest
tradingview.com TradingView
finance.yahoo.com Yahoo Finance
coinbase.com Coinbase
binance.com Binance`.split('\n').map((line) => {
    const space = line.indexOf(' ');
    return { u: 'https://' + line.slice(0, space), t: line.slice(space + 1) };
});
