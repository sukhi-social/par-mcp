#!/usr/bin/env ruby
# A minimal stdio MCP server in Ruby (no gems), standing in for a runner.
# Tool "run": reverses the given text.
require "json"

$stdout.sync = true

def reply(id, result) = puts(JSON.generate({ jsonrpc: "2.0", id: id, result: result }))
def error(id, code, message) = puts(JSON.generate({ jsonrpc: "2.0", id: id, error: { code: code, message: message } }))

TOOLS = [{
  name: "run",
  description: "Reverses the given text (implemented in Ruby).",
  inputSchema: { type: "object", properties: { text: { type: "string" } }, required: ["text"] }
}].freeze

$stdin.each_line do |line|
  next if line.strip.empty?
  msg = JSON.parse(line) rescue (error(nil, -32700, "Parse error"); next)
  id = msg["id"]
  next if id.nil? # notification
  case msg["method"]
  when "initialize"
    reply(id, { protocolVersion: msg.dig("params", "protocolVersion") || "2025-11-25",
                capabilities: { tools: {} }, serverInfo: { name: "ruby-runner", version: "0.1.0" } })
  when "ping" then reply(id, {})
  when "tools/list" then reply(id, { tools: TOOLS })
  when "tools/call"
    text = msg.dig("params", "arguments", "text")
    if msg.dig("params", "name") != "run"
      error(id, -32602, "Unknown tool")
    elsif !text.is_a?(String)
      reply(id, { content: [{ type: "text", text: "text must be a string" }], isError: true })
    else
      caller = msg.dig("params", "_meta", "io.github.par-mcp/auth", "sub")
      reply(id, { content: [{ type: "text", text: "#{text.reverse} (for #{caller || 'anonymous'})" }] })
    end
  else error(id, -32601, "Method not found")
  end
end
