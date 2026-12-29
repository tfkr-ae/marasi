return {
  request = function(request)
    -- Read settings inside the hook, so that a change applies to the next request.
    local settings = marasi:settings()
    if settings:get("enabled") and request:headers():has(settings:get("header")) then
      request:set_highlight(settings:get("highlight"))
    end
  end,
}
