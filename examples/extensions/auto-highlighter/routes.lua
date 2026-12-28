-- The colour setting, which the request hook uses too. Read it inside a handler,
-- so that a change applies to the next call.
local function highlight()
  return marasi:settings():get("highlight")
end

return {
  highlight = {
    description = "Highlight the chosen requests.",
    handler = function(input)
      local traffic = marasi:traffic()
      local colour = highlight()
      for _, id in ipairs(input.ids) do
        traffic:set_highlight(id, colour)
      end
      local noun = #input.ids == 1 and "request" or "requests"
      return { message = "Highlighted " .. #input.ids .. " " .. noun }
    end,
  },

  show_highlighted = {
    description = "Open the highlighted requests.",
    readonly = true,
    handler = function()
      return { open = { type = "query", query = "highlight = " .. highlight() } }
    end,
  },
}
