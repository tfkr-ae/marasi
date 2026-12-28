-- The highlight, from 1 to 8, given to requests with an Authorization header.
local HIGHLIGHT = 3

return {
  request = function(request)
    if request:headers():has("Authorization") then
      request:set_highlight(HIGHLIGHT)
    end
  end,
}
