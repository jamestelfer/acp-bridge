# Voice and anti-patterns

Full tone rules with good and bad examples. The condensed rules are in the parent `SKILL.md`.

## Tone and voice

### Register

Technical-professional. The reader knows their editor and CLI tools, but not this bridge. Use terms directly.

> `acp-bridge` translates Agent Client Protocol (ACP) messages over stdio into HTTP and SSE calls against a running `crush server`.

### Perspective

**Guides** use second person and the imperative.

**Good:**

- "Pass `--shared` so multiple agents can share one Crush server."
- "Run `just verify` before committing."

**Bad:**

- "We will now configure Paseo..."
- "Let's start a Crush server together..."
- "I recommend that you consider using shared mode..."

**Reference** uses third person and the declarative.

**Good:**

- "The directory where the bridge writes each run's diagnostic JSONL file."
- "A `session/set_mode` call updates the workspace's main agent in Crush and notifies other sessions in that directory."

**Bad:**

- "The directory you configure here is where your logs will go."
- "You can switch the workspace's main agent with `session/set_mode`."

Never use "I" or "we" in any content type.

### Directness

State facts and instructions plainly.

**Good:**

- "The bridge sends its environment only to local servers."
- "Use `--shared` when running more than one agent in the same directory."

**Bad:**

- "You might want to keep in mind that environment variables are somewhat sensitive..."
- "It's generally a good idea to use `--shared` for multiple agents..."

### Confidence with caveats

Make confident recommendations and state limitations without apology. Put bridge-wide limitations in the Limitations section of `introduction.md` or the relevant reference page.

**Good:**

> The bridge does not delegate file system or terminal access to the editor. Crush reads files from disk and runs commands itself, so unsaved editor buffers are invisible to the agent.

### Oxford comma

Use the Oxford comma in every serial list of three or more items.

- **Good:** "Linux, macOS, and Windows"
- **Bad:** "Linux, macOS and Windows"

Two-item lists take no comma: "HTTP and SSE".

## Anti-patterns

### Filler

Never use "Let's dive in", "In this guide, we will explore", "It's important to note", "As mentioned earlier", or "Now let's take a look at". Start with the content.

**Bad:**

> Now that we've installed the binary, let's take a look at Paseo. It's important to note that Paseo needs no plugin...

**Good:**

> ## Paseo
>
> Add a `crush` provider entry to `~/.paseo/config.json`. Paseo runs any ACP agent directly and needs no plugin.

### Hedging

Never use "You might want to consider", "It's generally a good idea", "You could potentially", or "In some cases, you might find". State the recommendation or leave it out.

**Bad:**

> You might want to consider setting `--log-level debug` when troubleshooting, as this could potentially show what Crush sent back.

**Good:**

> Set `--log-level debug` when troubleshooting. It records full ACP and Crush payloads in the diagnostic file.

### Rhetorical questions

Never ask the reader a question to introduce a fact.

**Bad:**

> So why does `--managed` fail when a second bridge opens the same directory? Because Crush locks its data directory.

**Good:**

> Crush locks each project's `.crush/` data directory to one server, so a second `--managed` bridge in the same directory fails to open it.

### Rhetorical scaffolding

These shapes stage a fact instead of stating it.

**Never use:**

- A count with a negative reveal: "three modes, none of which store credentials"
- "X, not Y, determines Z": "the first client, not the server, sets the workspace environment"
- Closing flourishes: "It is a bridge, not an agent."
- Inverted contrasts: "A reconnect does not drop the translator; only process exit does."
- Evidence as build-up: "Subagent reports are the clearest case:"
- Editorialising on intent: "The bridge deliberately refuses older servers."

**Bad:**

> The first client to open a directory, not the server's startup shell, determines its environment.

**Good:**

> The first client to open a directory sets its environment on the Crush server. Later clients with different variables do not replace it until the server restarts.

**Bad:**

> A missing model context window does not fail the turn; it only suppresses `usage_update`.

**Good:**

> When Crush does not report a model's context window, the bridge omits `usage_update` and continues the turn normally.

### Apologies

Never use "This might seem complicated, but", "Don't worry", or "While this can be confusing". If a page or feature has a gap, say so plainly.

**Bad:**

> Don't worry if subagent turn holding sounds complicated at first!

**Good:**

> Windows `--shared` support is cross-compiled and tested against `fakecrush`, not verified live on Windows. Use `--managed` as the fallback.

### Narrated transitions

Use headings to move between sections.

**Bad:**

> Now that your credentials are configured, let's move on to starting the bridge...

**Good:**

> ## Start the bridge
