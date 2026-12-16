import { expect } from '@playwright/test';
import { api, lab, needs, ok, onServer } from './lab';

export const IMAGE = 'busybox:1.37';

// A small app in two services: `notes` keeps one text in a volume, `web`
// passes it on. `web` exits for good when `notes` doesn't answer yet, so it
// only runs when the deploy waited for the healthcheck; `notes` starts late
// on purpose. `deploy.placement` has no effect on a single host.
export function composeFile(port: number, greeting: string): string {
  return `services:
  web:
    image: ${IMAGE}
    depends_on:
      notes:
        condition: service_healthy
    environment:
      GREETING: "${greeting}"
    ports:
      - "${port}:8080"
    command:
      - sh
      - -c
      - |
        wget -q -O /dev/null http://notes:8080/cgi-bin/notes || exit 1
        mkdir -p /www/cgi-bin
        echo "$$GREETING" > /www/index.html
        cat > /www/cgi-bin/notes <<'END'
        #!/bin/sh
        printf 'Content-Type: text/plain\\r\\n\\r\\n'
        [ "$$REQUEST_METHOD" = POST ] || exec wget -q -O - http://notes:8080/cgi-bin/notes
        cat > /tmp/in
        exec wget -q -O - --post-file=/tmp/in http://notes:8080/cgi-bin/notes
        END
        chmod +x /www/cgi-bin/notes
        trap exit TERM
        httpd -f -p 8080 -h /www & wait
    deploy:
      placement:
        constraints:
          - node.role == worker
  notes:
    image: ${IMAGE}
    volumes:
      - notes:/data
    command:
      - sh
      - -c
      - |
        mkdir -p /www/cgi-bin
        cat > /www/cgi-bin/notes <<'END'
        #!/bin/sh
        printf 'Content-Type: text/plain\\r\\n\\r\\n'
        [ "$$REQUEST_METHOD" = POST ] && cat > /data/notes.txt
        cat /data/notes.txt 2>/dev/null
        exit 0
        END
        chmod +x /www/cgi-bin/notes
        trap exit TERM
        sleep 4
        httpd -f -p 8080 -h /www & wait
    healthcheck:
      test: ["CMD-SHELL", "wget -q -O /dev/null http://127.0.0.1:8080/cgi-bin/notes"]
      interval: 2s
      timeout: 2s
      retries: 30
volumes:
  notes:
`;
}

export class App {
  constructor(readonly stack: string, readonly port: number) {}

  private url(path: string): string {
    return `http://${new URL(lab.baseURL).hostname}:${this.port}${path}`;
  }

  async get(path: string): Promise<string> {
    const res = await fetch(this.url(path), { signal: AbortSignal.timeout(10_000) });
    if (!res.ok) throw new Error(`GET ${path}: ${res.status}`);
    return (await res.text()).trim();
  }

  async write(text: string) {
    const res = await fetch(this.url('/cgi-bin/notes'), { method: 'POST', body: text, signal: AbortSignal.timeout(10_000) });
    if (!res.ok) throw new Error(`POST notes: ${res.status}`);
    // The app answers with the stored text, after the headers.
    expect((await res.text()).trim(), 'the app stored the note').toBe(text);
  }

  async greets(text: string) {
    await expect.poll(() => this.get('/').catch((e) => String(e)), { timeout: 60_000 }).toBe(text);
  }

  notes(): Promise<string> {
    return this.get('/cgi-bin/notes');
  }

  // The file as it lies in the stack's volume, read without the app.
  noteFile(): Promise<string> {
    return this.inVolume('cat notes.txt');
  }

  inVolume(command: string): Promise<string> {
    return onServer(`sudo sh -c 'dir=$(docker volume inspect -f "{{.Mountpoint}}" ${this.stack}_notes) && cd "$dir" && ${command}'`);
  }

  containers(format: string): Promise<string> {
    return onServer(`sudo docker ps -a --filter label=com.docker.compose.project=${this.stack} --format '${format}' | sort`);
  }

  async remove() {
    const ctx = await api();
    await ctx.delete(`/api/v1/stacks/${this.stack}?stop=true&networks=true&volumes=true`, { timeout: 120_000 });
    await ctx.dispose();
  }
}

export const imageReady = () =>
  needs(`image ${IMAGE} can be pulled on the server`, () => onServer(`sudo docker pull -q ${IMAGE}`, 180_000));

export async function deployedApp(stack: string, port: number, greeting: string): Promise<App> {
  const ctx = await api();
  await ok(await ctx.post('/api/v1/stacks', { data: { name: stack, compose: composeFile(port, greeting) } }));
  await ok(await ctx.post(`/api/v1/stacks/${stack}/deploy`, { timeout: 180_000 }));
  await ctx.dispose();
  const app = new App(stack, port);
  await app.greets(greeting);
  return app;
}
