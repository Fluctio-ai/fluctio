---
name: data-analysis
description: Analyze data with Python (pandas), process CSV/JSON/Excel files, compute statistics, and draw charts and plots. Use when the user asks about data processing, statistics, analysis, or wants a chart from a table or file.
metadata:
  fluctio:
    always: false
---

# Data Analysis

Run the analysis in the sandbox with `exec` — actually run it, don't just show
code. The rules below are what differs from a plain Python setup.

## Where things are

- **Input files** the user uploads (CSV, Excel, JSON, ...) arrive in the
  workspace. `exec` starts there, so plain relative paths work:
  `pd.read_csv("sales.csv")`. `list_dir(".")` shows what was attached.
- **Outputs** go in the workspace too (`./chart.png`, `./cleaned.csv`), never
  in `/tmp` — the sandbox is rebuilt after idle time and `/tmp` is wiped.
- Write cleaned or derived data to new files instead of overwriting the
  user's originals.

## Packages

Already in the sandbox: python3, numpy, matplotlib, requests. **pandas and
openpyxl are not installed** — install them before use:

```bash
pip install --break-system-packages pandas openpyxl
```

Debian's system Python refuses a bare `pip install` (PEP 668); the flag is the
container-safe escape hatch. Installs are lost when the sandbox is rebuilt, so
repeat the install when a session starts with `ModuleNotFoundError`. PyPI is
reached through a mirror that is already configured — don't change the index.

## A typical run

```python
import pandas as pd

df = pd.read_csv("sales.csv")

# Look before computing: shape, types, missing values, a few rows
print(df.shape)
print(df.dtypes)
print(df.isna().sum())
print(df.head())

# ...clean, aggregate, compare...
summary = df.groupby("region")["revenue"].agg(["sum", "mean", "count"])
print(summary)

summary.to_csv("revenue_by_region.csv")   # deliverable → workspace
```

Keep printed output short: `exec` returns at most 32 KB, and a long
`print(df)` of a big frame is cut off. Print summaries (`describe()`,
`head()`, aggregates) and write full results to a file.

## Charts

```python
import matplotlib
matplotlib.use("Agg")          # the sandbox has no display
import matplotlib.pyplot as plt

# Chinese/Japanese/Korean labels need a CJK font (Noto CJK is installed);
# without this the labels render as empty boxes.
plt.rcParams["font.sans-serif"] = ["Noto Sans CJK SC", "Noto Sans CJK JP", "DejaVu Sans"]
plt.rcParams["axes.unicode_minus"] = False

summary.plot(kind="bar", y="sum", legend=False)
plt.title("Revenue by region")
plt.tight_layout()
plt.savefig("revenue_by_region.png", dpi=150)
plt.close()
```

Show a chart by referencing the saved file in your reply, so the runtime
delivers it to the user's channel:

    ![Revenue by region](/workspace/revenue_by_region.png)

Don't print the image as base64 and don't build `data:` URLs — the output
limit truncates them and IM channels can't display them.

## Formats

- **CSV / JSON / JSONL**: built into pandas (`read_csv`, `read_json`).
- **Excel (.xlsx)**: needs openpyxl (installed above); `pd.read_excel`.
- **Large files**: read in chunks (`chunksize=`) or select columns
  (`usecols=`) and aggregate per chunk instead of loading everything.

## Longer jobs

`exec` times out after 120 s by default; pass `timeout` (up to 600) for slow
imports or big files. Write the script to a file (`./analyze.py`) rather than
squeezing multi-line code into one command.
