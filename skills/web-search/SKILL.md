---
name: web-search
description: Search the web and fetch web pages. Use when the user asks to search for information, look something up, read a URL, or check current facts.
metadata:
  fluctio:
    always: false
---

# Web Search

Use the built-in tools when they are in your tool list; fall back to the
sandbox only when they are missing or don't work for a page.

## Tools first

- **`web_fetch(url, max_length)`** — fetch one known URL and get its plain
  text (up to 10,000 characters by default). Use it directly when the user's
  message contains a URL or a bare domain; no search is needed first.
- **`web_search(query, count)`** — find pages when there is no URL yet
  ("search", "latest", "news", "compare", "nearby"). It returns titles, URLs
  and snippets; then `web_fetch` the pages that matter.

  `web_search` only exists when the operator configured a search provider. If
  it is not in your tool list, see "Without the tools" below.

How to use them well:

- Write the search query as a standalone phrase: resolve pronouns to the
  actual names, keep the distinctive keywords, drop filler. "React 19
  useActionState behavior" finds more than repeating the user's sentence.
- Never guess or construct URLs from memory. Take them from search results or
  the user, then fetch that exact URL.
- Don't retry a URL that already failed this turn — the runtime refuses it.
  Pick a different source instead.
- Don't fetch search-result pages (`google.com/search`, `bing.com/search`,
  `baidu.com/s`) with `web_fetch`; that is what `web_search` is for.
- A concrete page that answers 401/403/429, shows a captcha, or needs
  JavaScript: load it with the camoufox-cli skill in the sandbox instead of
  retrying `web_fetch`.

## Without the tools

The sandbox already has `curl` and Python's `requests`, `beautifulsoup4` and
`lxml` — don't install them again.

Fetch and extract a page (write it to `./fetch.py`, then `python3 fetch.py`):

```python
import requests
from bs4 import BeautifulSoup

resp = requests.get("https://example.com/article", timeout=30,
                    headers={"User-Agent": "Mozilla/5.0"})
resp.raise_for_status()
text = BeautifulSoup(resp.text, "lxml").get_text("\n", strip=True)
print(text[:8000])
```

Search without `web_search` is a last resort: request a search engine's HTML
results page from the sandbox (`https://www.bing.com/search?q=...` or
`https://html.duckduckgo.com/html/?q=...`) and extract the result links. It is
brittle — engines change their markup and may block automated requests. If it
fails, say plainly that web search isn't configured and a search provider can
be added on the dashboard's Tools page; `web_fetch` still works for URLs.

## Answering

- Answer from what you actually fetched, and cite the URLs you used.
- For anything time-sensitive, check the source's date and prefer the primary
  one (official docs, the project's release page) over summaries.
- Summarize; quote the short passages that matter instead of dumping pages.
- Say plainly when something could not be verified; don't fill gaps with
  plausible-sounding details.
