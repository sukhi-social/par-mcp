#!/usr/bin/env ruby
# A stdio MCP server for testing restarts. Each start bumps a counter kept in
# the file given as the first argument, and is named after it:
#   pid    - returns the process id
#   crash  - exits the process without answering
#   gen_N  - exists only in the N-th start (to test tool list changes)
#   slow   - answers after the given number of seconds
require "json"

$stdout.sync = true
state = ARGV.fetch(0)
gen = (File.exist?(state) ? File.read(state).to_i : 0) + 1
File.write(state, gen.to_s)

def reply(id, result) = puts(JSON.generate({ jsonrpc: "2.0", id: id, result: result }))
def text(id, s) = reply(id, { content: [{ type: "text", text: s }] })
empty = { type: "object", properties: {} }
tools = [
  { name: "pid", description: "pid", inputSchema: empty },
  { name: "crash", description: "crash", inputSchema: empty },
  { name: "gen_#{gen}", description: "generation", inputSchema: empty },
  { name: "slow", description: "slow", inputSchema: { type: "object", properties: { seconds: { type: "number" } } } },
]

$stdin.each_line do |line|
  msg = JSON.parse(line)
  id = msg["id"]
  next if id.nil?
  case msg["method"]
  when "initialize"
    reply(id, { protocolVersion: msg.dig("params", "protocolVersion"), capabilities: { tools: {} },
                serverInfo: { name: "flaky", version: "0" } })
  when "tools/list" then reply(id, { tools: tools })
  when "tools/call"
    case msg.dig("params", "name")
    when "pid" then text(id, Process.pid.to_s)
    when "crash" then exit!(1)
    when "slow"
      Thread.new(id, msg.dig("params", "arguments", "seconds").to_f) { |i, secs| sleep secs; text(i, "slept #{secs}") }
    else text(id, "gen #{gen}")
    end
  else reply(id, {})
  end
end
