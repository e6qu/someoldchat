// A single-connection development probe. Use a Slack SDK for automatic reconnects.
export async function connectRelay({
  SAMEOLDCHAT_API_URL = 'http://127.0.0.1:8080/api/',
  SLACK_APP_TOKEN, SLACK_BOT_TOKEN, SLACK_WEBHOOK_URL,
}, report = console.log) {
  const api = new URL(SAMEOLDCHAT_API_URL);
  const hook = new URL(SLACK_WEBHOOK_URL);
  if (api.pathname !== '/api/' || hook.origin !== api.origin || !hook.pathname.startsWith('/services/')) {
    throw new Error('Use the API and webhook URLs from the same installation.');
  }
  async function call(method, token, body) {
    const response = await fetch(new URL(method, api), {
      method: 'POST', redirect: 'error',
      headers: { authorization: `Bearer ${token}`, 'content-type': 'application/json' },
      body: JSON.stringify(body),
    });
    const data = await response.json();
    if (!data.ok) throw new Error(`${method} failed: ${data.error}`);
    return data;
  }
  const bot = await call('auth.test', SLACK_BOT_TOKEN, {});
  const { url } = await call('apps.connections.open', SLACK_APP_TOKEN, {});
  const socket = new WebSocket(url);
  const seen = new Set();
  async function handle({ type, envelope_id, payload }) {
    if (type === 'hello') {
      const response = await fetch(hook, {
        method: 'POST', redirect: 'error',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ text: 'Relay connected. Mention @Relay or run /relay-check.' }),
      });
      if (!response.ok || await response.text() !== 'ok') throw new Error('Webhook failed');
      report('Relay connected');
      return;
    }
    if (!envelope_id) return;
    if (type === 'slash_commands' && payload.command === '/relay-check') {
      socket.send(JSON.stringify({ envelope_id, payload: { response_type: 'ephemeral', text: 'Relay is listening.' } }));
      return;
    }
    socket.send(JSON.stringify({ envelope_id }));
    const event = payload?.event;
    if (event?.type !== 'app_mention' || event.user === bot.user_id || seen.has(payload.event_id)) return;
    seen.add(payload.event_id);
    if (seen.size > 500) seen.delete(seen.values().next().value);
    await call('chat.postMessage', SLACK_BOT_TOKEN, {
      channel: event.channel, thread_ts: event.thread_ts || event.ts, text: 'Relay received your mention.',
    });
    report('Thread reply sent');
  }
  socket.addEventListener('message', ({ data }) => {
    handle(JSON.parse(data)).catch(() => report('Delivery failed. Check grants, channel membership and the webhook.'));
  });
  socket.addEventListener('error', () => report('Socket Mode connection failed.'));
  socket.addEventListener('close', () => report('Disconnected. Restart this example to reconnect.'));
  return socket;
}

if (import.meta.main) {
  try {
    await connectRelay(process.env);
  } catch {
    console.error('Could not start Relay. Check the API URL, webhook and tokens from your installation.');
    process.exitCode = 1;
  }
}
