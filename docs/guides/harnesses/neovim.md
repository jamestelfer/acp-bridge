# Configure Neovim

This guide connects [Neovim][neovim] to `acp-bridge` through [CodeCompanion.nvim][codecompanion] or [avante.nvim][avante].

> [!NOTE]
> Derived from upstream [CodeCompanion][codecompanion-acp] and [avante.nvim][avante-config] documentation. Not yet verified live against `acp-bridge`.

## Prerequisites

- `acp-bridge` installed on your `PATH` (see [Installation](../../../README.md#installation)).
- Crush `v0.105.0` or later installed on your `PATH`.
- Provider credentials exported in your shell or set in the plugin's `env` table (see [Configure provider credentials](../provider-credentials.md)).

## CodeCompanion.nvim

1. Register a custom `crush` ACP adapter in your `codecompanion` setup:

   ```lua
   require("codecompanion").setup({
     adapters = {
       acp = {
         crush = function()
           local helpers = require("codecompanion.adapters.acp.helpers")
           return {
             name = "crush",
             formatted_name = "Crush",
             type = "acp",
             roles = {
               llm = "assistant",
               user = "user",
             },
             commands = {
               default = { "acp-bridge", "--shared" },
             },
             defaults = {
               mcpServers = {},
               timeout = 20000,
             },
             env = {
               ANTHROPIC_API_KEY = "ANTHROPIC_API_KEY",
             },
             parameters = {
               protocolVersion = 1,
               clientCapabilities = {},
               clientInfo = {
                 name = "CodeCompanion.nvim",
                 version = "1.0.0",
               },
             },
             handlers = {
               lifecycle = {
                 setup = function()
                   return true
                 end,
                 auth = function()
                   return true
                 end,
               },
               request = {
                 build_messages = helpers.build_messages,
               },
             },
           }
         end,
       },
     },
     interactions = {
       chat = {
         adapter = "crush",
       },
     },
   })
   ```

2. Reload Neovim and open a chat buffer with `:CodeCompanionChat adapter=crush`.

## avante.nvim

1. Add a `crush` entry under `acp_providers` in your `avante` configuration:

   ```lua
   vim.g.avante = {
     provider = "crush",
     acp_providers = {
       crush = {
         command = "acp-bridge",
         args = { "--shared" },
         env = {
           HOME = os.getenv("HOME"),
           PATH = os.getenv("PATH"),
           ANTHROPIC_API_KEY = os.getenv("ANTHROPIC_API_KEY"),
         },
       },
     },
   }

   require("avante").setup()
   ```

2. Reload Neovim and select Crush with `:AvanteSwitchProvider crush`.

## Notes

- **Unsaved buffers:** Crush reads files directly from disk ([ADR 12](../../adr/0012-no-editor-fs-terminal-delegation.md)). Write modified buffers (`:w`) before prompting Crush to inspect or edit them.
- **No `authenticate` method:** `acp-bridge` does not advertise ACP authentication methods; leave `auth_method` unset and provide credentials through `env` or local Crush auth.

[neovim]: https://neovim.io
[codecompanion]: https://github.com/olimorris/codecompanion.nvim
[codecompanion-acp]: https://github.com/olimorris/codecompanion.nvim/blob/main/doc/configuration/adapters-acp.md
[avante]: https://github.com/yetone/avante.nvim
[avante-config]: https://github.com/yetone/avante.nvim/blob/main/lua/avante/config.lua
