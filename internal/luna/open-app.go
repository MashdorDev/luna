package luna

import "net/http"

// Telegram only allows web links in bot messages and opens them in its own
// browser, so the Sol digest links here and this page hands off to the Spark
// app (LUNA-49). Spark has no documented link to a single email, so it opens
// at the inbox. The button covers browsers that block the automatic jump.
const openSparkPage = `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Opening Spark</title>
<style>
body{font:17px -apple-system,system-ui,sans-serif;background:#111;color:#eee;display:grid;place-items:center;min-height:100vh;margin:0}
a{display:block;padding:14px 28px;border-radius:12px;background:#2f6fed;color:#fff;text-decoration:none;font-weight:600;text-align:center}
p{color:#999;font-size:14px;text-align:center}
</style></head>
<body><main><a href="readdle-spark://">Open Spark</a><p>Opening Spark...</p></main>
<script>location.href = "readdle-spark://"</script>
</body></html>`

func handleOpenSpark(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(openSparkPage))
}
