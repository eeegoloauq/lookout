# Roadmap

Maintenance work is in the [design notes](docs/design.md#maintenance).

## Event alerts from other systems

Let host scripts send one-off alerts (a container failed to start, a storage pool is
missing after boot, an update needs attention) through Lookout instead of calling
Telegram themselves, so every alert shares the durable queue, batching, reminders
and delivery checks.

- An `event` check type next to `push`: each call carries a severity and a short
  message and opens or resolves an incident, rather than resetting a dead-man timer.
- One token per sending system, scoped to its own event checks. The sender only
  pushes; Lookout never holds credentials for the systems that report to it.
- Messages are treated as untrusted text: length limit, escaped before rendering in
  Telegram or the web page, and senders must not include secrets.
- Planned maintenance windows that hold notifications for chosen checks and send
  one summary when the window ends.
