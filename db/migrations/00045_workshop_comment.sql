-- The comment the Workshop is seeded with (00001) described Lua functions that
-- no longer exist. This replaces it in new and existing projects, but only
-- where the source is still exactly that default: a source the user changed
-- in any way stays as it is (docs/agents/maps/built-in-extensions.md).
-- TestWorkshopComment checks the new comment against the Lua API.

-- +goose Up
-- +goose StatementBegin
UPDATE extensions
SET lua_content = '--[[
Welcome to the Marasi Workshop

Marasi calls the functions you define here for each request and response in
scope. To try it, copy this example below the comment:

function processRequest(request)
	request:headers():set("X-Workshop", "hello")
	print(request:method(), request:path())
end

function processResponse(response)
	response:headers():set("X-Workshop", "hello")
	print(response:status_code(), response:content_type())
end

Everything you can call: run marasi extension api, or read
https://marasi.app/docs/
]]--
'
WHERE name = 'workshop' AND source_url = 'marasi-internal'
  AND lua_content = '--[[
Welcome to the Marasi Workshop

You have access to two global objects: marasi and extension.

- marasi
	- config: marasi:config() 
		- Description: Returns the configuration directory path.
		- Usage: local configDir = marasi:config()

	- get_map: marasi:get_map()
		- Description: Retrieves all the requests and responses handled by the proxy.
		- Usage: local map = marasi:get_map()

	- request_builder: marasi:request_builder()
		- Description: Creates a new RequestBuilder object, allowing you to construct and send custom HTTP requests.
		- Usage:
			local builder = marasi:request_builder()
			builder:Method("GET")
			builder:URL("https://example.com")
			builder:Header("Content-Type", "application/json")
			builder:Send()

- extension
	- log: extension:log("message", "INFO/DEBUG/WARN/ERROR/FATAL")
		- Description: Logs a message with a specified severity level.
		- Usage: extension:log("This is an info message", "INFO")

	- settings: extension:settings()
		- Description: Retrieves the settings for the current extension as a table.
		- Usage: local settings = extension:settings()

	- set_settings: extension:set_settings(settings)
		- Description: Updates the settings for the current extension. The settings argument should be a table.
		- Usage:
			local newSettings = { key = "value" }
			extension:set_settings(newSettings)

You can also define custom handlers for processing requests and responses intercepted by the proxy:

- processRequest(request)
	- Description: Called when a request is intercepted by the proxy.
	- Parameters: request - A Request object with methods to inspect or modify the HTTP request.
	- Example:
		function processRequest(request)
			print("Request ID:", request:ID())
			print("Request Method:", request:Method())

			-- Example: Modifying headers
			request:Headers():Set("X-Custom-Header", "CustomValue")
			local contentType = request:Headers():Get("Content-Type")
			print("Content-Type:", contentType)
		end

- processResponse(response)
	- Description: Called when a response is intercepted by the proxy.
	- Parameters: response - A Response object with methods to inspect or modify the HTTP response.
	- Example:
		function processResponse(response)
			print("Response ID:", response:ID())
			print("Response Status:", response:Status())

			-- Example: Deleting a header
			response:Headers():Del("X-Unwanted-Header")
		end

Header Methods:
- Get: header:Get(name)
	- Description: Retrieves the value of a specified header.
	- Usage: local value = header:Get("Content-Type")

- Set: header:Set(name, value)
	- Description: Sets or updates the value of a specified header.
	- Usage: header:Set("Authorization", "Bearer token")

- Add: header:Add(name, value)
	- Description: Adds a new value to a header that supports multiple values.
	- Usage: header:Add("X-Custom-Header", "value")

- Del: header:Del(name)
	- Description: Deletes a specified header.
	- Usage: header:Del("X-Unwanted-Header")

RequestBuilder Methods:
- Method: builder:Method(method)
	- Description: Sets the HTTP method (e.g., "GET", "POST").

- URL: builder:URL(url)
	- Description: Sets the request URL.

- Body: builder:Body(body)
	- Description: Sets the request body.

- Header: builder:Header(name, value)
	- Description: Adds a custom header to the request.

- Cookie: builder:Cookie(name, value)
	- Description: Adds a cookie to the request.

- Send: builder:Send()
	- Description: Sends the constructed request and returns the response body.

Example Usage:
	local builder = marasi:request_builder()
	builder:Method("POST")
	builder:URL("https://api.example.com/submit")
	builder:Header("Content-Type", "application/json")
	builder:Body({"key": "value"}) (With single quotes)
	local response = builder:Send()
	print("Response:", response)

Notes:
- Make sure to configure your requests properly before sending them.
- Use extension:log to keep track of important events or errors in your Lua code.
- You can customize the behavior of the proxy by defining processRequest and processResponse functions.

Happy coding!
]]--
';
-- +goose StatementEnd

-- +goose Down
-- Nothing to undo: the source is a comment, and the old one was wrong.
SELECT 1;
