-- The highlight, from 1 to 8, that both actions use.
local HIGHLIGHT = 3

return {
  highlight = {
    description = "Highlight the chosen requests.",
    handler = function(input)
      local traffic = marasi:traffic()
      for _, id in ipairs(input.ids) do
        traffic:set_highlight(id, HIGHLIGHT)
      end
      local noun = #input.ids == 1 and "request" or "requests"
      return { message = "Highlighted " .. #input.ids .. " " .. noun }
    end,
  },

  show_highlighted = {
    description = "Open the highlighted requests.",
    readonly = true,
    handler = function()
      return { open = { type = "query", query = "highlight = " .. HIGHLIGHT } }
    end,
  },
}
