# Diablet

[English](./README.md) · **Español**

**Un espacio de trabajo para programar con IA en tu propio servidor, sin dependencias externas de código.** Diablet usa la biblioteca estándar de Go y un único archivo `index.html` nativo. Se distribuye en Docker con Chromium en modo headless. Ofrece a cualquier modelo de lenguaje, local o de última generación, **una herramienta universal (`bash`)**, **memoria JSONL transparente y editable**, **vistas previas de miniapps locales** en el ordenador o el móvil y **un perímetro de red con controles de salida**. Se inspira en **[The Bitter Lesson](http://www.incompleteideas.net/IncIdeas/BitterLesson.html)** de Rich Sutton y en **[FreeHand](https://github.com/microsoft/FreeHand)** de Microsoft Research.

<p align="center">
  <img src="./docs/hero-v2.1.png" alt="Diablet v2.1.0: espacio de trabajo de IA autoalojado sin dependencias externas y cliente nativo Linux opcional en GTK3, WebKitGTK y VTE" width="100%">
</p>

- **0 dependencias en el servidor.** Solo se usa la biblioteca estándar de Go (`go.mod` no contiene ninguna entrada `require`) y los 5 binarios de servidor y CLI compilan estáticos con `CGO_ENABLED=0`. *(El cliente de escritorio Linux opcional en `cmd/desktop` enlaza únicamente bibliotecas nativas firmadas del sistema operativo: GTK3, WebKitGTK 4.1 y VTE 2.91.)*
- **0 dependencias en la interfaz.** Un único `index.html` autónomo con HTML, CSS, JS, SSE, `<dialog>` y soporte para PWA nativos.
- **1 herramienta universal (`bash`).** Los tiempos de espera son configurables (`timeout_seconds`). Los procesos se ejecutan sin privilegios como `AGENT_UID:AGENT_GID` y solo reciben las variables de entorno permitidas. No heredan claves de API ni la clave maestra.
- **Navegación, vistas previas y cliente de escritorio opcional.** El agente controla Chromium en modo headless mediante CDP (`127.0.0.1:9222`). Abre el lienzo para ver una miniapp local en `/preview/<puerto>/` desde el ordenador o el móvil. Para navegar de forma interactiva y abrir terminales VTE locales/SSH junto al chat, usa el cliente Linux opcional [diablet-desktop](./cmd/desktop/README.md) (con favoritos, pegado `Ctrl+V` de capturas y presets `⚙` en caliente); `desktop-tab` y `desktop-term` solo pueden leer la pestaña activa cuando activas manualmente su interruptor (estrictamente solo lectura).
- **Visión desde `bash` (`DIABLET_IMAGE:`).** Al imprimir `DIABLET_IMAGE:/path/to/shot.png`, la imagen se guarda en `$WORKSPACE/.diablet/media/`, aparece en el chat como miniatura ampliable y se envía como imagen a los modelos multimodales.
- **Memoria de trabajo editable y recuperación de contexto.** El chat visible se guarda en `$WORKSPACE/.diablet/sessions/<id>.jsonl` y la copia que el modelo puede editar, en `$DIABLET_MEMORY`. Incluye `/compact`, recuperación automática cuando se supera la ventana de contexto y un inspector en directo de contexto, uso, archivos, Git y claves.
- **Subagente temporal (`scout`).** Interfaz de línea de comandos nativa de Unix (`/usr/local/bin/scout` sobre `/tmp/diablet-scout.sock`) y API HTTP (`/api/scout`). Intenta limitar la recursión a un nivel mediante `SO_PEERCRED` y `/proc/<pid>/stat`, admite como máximo dos ejecuciones simultáneas y dispone de un visor en directo y de un selector de modelo propio.
- **Proveedores y detección dinámica de los niveles de razonamiento.** Compatible con OpenAI (Chat Completions, Responses API e inicio de sesión oficial **Sign in with ChatGPT** mediante OAuth), OpenRouter, Z.ai, `llama-server`, [Tintero](https://github.com/GodGMN/tintero), Ollama, vLLM, SGLang, LM Studio y servidores compatibles con OpenAI. Detecta los niveles disponibles mediante `/props`, `/api/show` y `/models`. Al cambiar a un modelo incompatible con el nivel seleccionado, vuelve a `Auto`.
- **Protección predeterminada (`diablet-gate`).** Aislamiento mediante dos redes (`internal: true` para `diablet`), proxy de salida basado en `scratch` que previene SSRF y la reasignación de DNS y bloquea los rangos de la LAN, la Tailnet y los servicios de metadatos (`ALLOWED_PRIVATE_UPSTREAMS` vacío por defecto). Incluye `cap_drop: [ALL]`, `no-new-privileges`, un directorio `/config` con permisos `0700 root:root` (archivos secretos `0600`) y autenticación por cookie con HMAC-SHA256.
- **Observabilidad opcional sin coste cuando está desactivada.** Conecta [Arize Phoenix](https://github.com/Arize-ai/phoenix) mediante un socket Unix privado de solo escritura con permisos `0700`/`0600` (`/run/gate/phoenix.sock`), con modo **Sin trazas** por sesión (omite spans a Phoenix cuando está activo y omite logs en `.diablet/scouts/`) y **purga completa** por sesión (`?purge=1`).

Consulta la especificación técnica en [ARCHITECTURE.md](./ARCHITECTURE.md), el modelo de amenazas completo en [SECURITY.md](./SECURITY.md), los resultados de las pruebas SOTA, caché KV, recuperación de contexto y subagentes en [BENCHMARKS.md](./BENCHMARKS.md) y el historial de versiones en [CHANGELOG.md](./CHANGELOG.md).

---

## Inicio rápido en local (anfitrión Linux, sin `sudo`)

- **Anfitrión soportado:** **solo Linux** (Docker Engine + Docker Compose v2 y Python 3 o `realpath -m` para validar las rutas de montaje; la creación inicial de `/help` requiere Python 3). Docker Desktop en macOS/Windows y WSL2 no están soportados por ahora debido al manejo de UID y permisos en los montajes.
- **Clientes soportados:** cualquier navegador o dispositivo PWA (Linux, macOS, Windows, Android o iOS), o el cliente nativo opcional para Linux [diablet-desktop](./cmd/desktop/README.md) *(recomendado en escritorio Linux; funciona igual contra `http://127.0.0.1:8080` en local que contra un servidor remoto por Tailscale)*.

> [!WARNING]
> **Úsalo bajo tu propia responsabilidad.** Diablet concede al modelo ejecución autónoma de `bash` dentro del contenedor con salida a Internet público y **sin confirmaciones por comando**. Revisa el [modelo de amenazas](#seguridad-y-modelo-de-amenazas) y [SECURITY.md](./SECURITY.md) antes de montar repositorios reales, autorizar servicios locales o consumir saldo de API. Se ofrece *tal cual* bajo la [licencia MIT](./LICENSE), sin garantía; eres el único responsable de lo que montas, autorizas y ejecutas.

```bash
git clone https://github.com/shortestday/diablet.git
cd diablet
./install.sh
```

El instalador `./install.sh` realiza estos pasos automáticamente.

1. Crea `.env` a partir de `.env.example` con tu `UID:GID` y un puerto local (por defecto, `8080`). Las opciones `--port`, `--workspace`, `--config` y `--projects` tienen prioridad sobre las variables exportadas, que a su vez tienen prioridad sobre `.env`. El instalador pasa a Compose las rutas absolutas validadas y sin solapamientos. Solo guarda en `.env` los cambios indicados explícitamente mediante opciones.
2. Crea en el equipo anfitrión los directorios de trabajo, configuración (`0700`) y proyectos. Si el espacio de trabajo es nuevo, añade el comando opcional `/help`, que consulta la documentación de solo lectura de `/app/docs/` sin añadir tokens fijos al prompt del sistema.
3. Compila e inicia `diablet` y `diablet-gate` con acceso desde el anfitrión exclusivamente por `127.0.0.1`.
4. Muestra la URL local exacta y la clave maestra generada automáticamente.

Abre la **Local URL** que muestra `./install.sh` (normalmente `http://127.0.0.1:8080`), desbloquea Diablet con la clave maestra y pulsa el engranaje (**Inventario de modelos**) para configurar tus proveedores o **iniciar sesión con ChatGPT (OAuth)**. También puedes escribir `/help <pregunta>` para consultar al modelo sobre Diablet con la documentación local del contenedor en `/app/docs/`.

> **Consultar o cambiar la clave maestra**
>
> La clave maestra (`/config/auth.token`) **no caduca**. Las sesiones del navegador usan una cookie HMAC `HttpOnly` de **90 días** (`diablet_session`). Cuando caduque la cookie, vuelve a desbloquear la aplicación con la misma clave maestra. Puedes cambiar la clave en cualquier momento para revocar de inmediato todas las cookies y claves de dispositivo activas. Se conservan los chats, el espacio de trabajo, los modelos y la conexión OAuth con ChatGPT.
>
> ```bash
> # Read current master key (no sudo required)
> docker exec diablet cat /config/auth.token
>
> # Rotate master key (invalidates existing cookies and device keys)
> # Clear DIABLET_AUTH_TOKEN in .env and remove any shell override first.
> unset DIABLET_AUTH_TOKEN
> docker exec diablet python3 -c 'import secrets, pathlib; pathlib.Path("/config/auth.token").write_text(secrets.token_hex(32) + "\n")' &&
>   docker compose up -d --force-recreate diablet &&
>   docker exec diablet cat /config/auth.token
> ```

### Actualización y CLI del anfitrión

`./install.sh` crea el enlace `~/.local/bin/diablet` (apuntando a `./scripts/diablet`, sin `sudo`) para gestionar Diablet desde cualquier carpeta. Las actualizaciones son siempre explícitas (sin *auto-updater* en segundo plano) y conservan intactos `.env`, `config/` (clave maestra, modelos, OAuth), `workspace/` (sesiones, `.toolbox/`, `work/`), `projects/` y `docker-compose.override.yml`:

```bash
# Traer los últimos cambios, guardar imágenes :rollback, reconstruir y verificar aislamiento (9/9)
diablet update          # equivalente a ./update.sh

# Fijar un tag concreto, o recompilar también el cliente nativo de escritorio Linux
diablet update --tag v2.3.0
diablet update --desktop

# Volver a la imagen Docker anterior si algo falla
diablet rollback        # equivalente a ./update.sh --rollback

# Atajos del día a día
diablet key             # mostrar clave maestra
diablet verify          # auditoría de aislamiento (9 checks)
diablet status          # docker compose ps
diablet logs            # seguir logs de contenedores
```

---

## Despliegue en un servidor con HTTPS de Tailscale y PWA móvil

Diablet publica el puerto del anfitrión exclusivamente en `127.0.0.1` (nunca en `0.0.0.0`) con `restart: unless-stopped`. Para acceder desde el portátil y el móvil con certificados TLS automáticos y sin abrir puertos públicos, usa uno de estos comandos.

```bash
# Standard HTTPS (:443 on your Tailnet)
tailscale serve --bg http://127.0.0.1:8080

# Or on a dedicated HTTPS port if :443 is already in use
tailscale serve --bg --https=8445 http://127.0.0.1:8080
```

### Conectar servidores de modelos locales (llama-server, Tintero, Ollama, vLLM, LM Studio)

El contenedor `diablet` se ejecuta en una red Docker aislada con `internal: true`. El proxy bloquea por defecto las IP privadas de la LAN y de Tailscale con `HTTP 403`. Para permitir un servidor de inferencia local, añade su dirección exacta `host:port` a `ALLOWED_PRIVATE_UPSTREAMS` en `.env` y vuelve a crear `diablet-gate`.

```bash
# Example: Ollama on the Docker host or llama-server/vLLM over Tailscale
ALLOWED_PRIVATE_UPSTREAMS=host.docker.internal:11434,100.64.0.10:8001
docker compose up -d diablet-gate
```

### Toolchains opcionales en el contenedor (`EXTRA_APT_PACKAGES`)

La imagen predeterminada se mantiene ligera (`bash`, `python3`, `git`, `jq`, `curl` y Chromium). Si sueles compilar o probar proyectos en otro lenguaje dentro de Diablet (por ejemplo Go con `-race`, Node o C/C++), puedes instalar paquetes Debian mediante el argumento opcional `EXTRA_APT_PACKAGES` en un `docker-compose.override.yml` local (ignorado en Git) sin congelar futuros despliegues:

```yaml
services:
  diablet:
    build:
      context: .
      args:
        EXTRA_APT_PACKAGES: "golang-go gcc libc6-dev"
```

Después reconstruye solo `diablet` con `docker compose up -d --build diablet`. Cuando `EXTRA_APT_PACKAGES` está vacío no se añade ningún paquete a la imagen.

### Cliente nativo de escritorio para Linux (opcional, recomendado en Linux)

**No** necesitas el cliente de escritorio para usar Diablet: desde cualquier navegador o PWA ya tienes todo el núcleo operativo. Si trabajas en un PC Linux, compilar el cliente nativo opcional en GTK3 + WebKitGTK 4.1 + VTE 2.91 (`0` Electron, `0` dependencias Go) añade un navegador aislado junto al chat (favoritos, DevTools `F12`, zoom `Ctrl+rueda`, puente de solo lectura `Share tab` con texto/captura/`snapshot` y control explícito `Control tab: OFF` por acciones tipadas sobre `@eN` que se apaga solo al cambiar/cerrar/ocultar pestaña), terminales VTE locales/SSH con presets `⚙` en caliente (puente de solo lectura `Share term`), pegado `Ctrl+V` de capturas en el chat y notificaciones nativas de escritorio. Funciona igual en local (`http://127.0.0.1:8080`) que contra un servidor remoto (`https://…`).

Consulta [cmd/desktop/README.md](./cmd/desktop/README.md) para ver los comandos de librerías en **Debian / Ubuntu / Pop!_OS / Mint**, **Fedora**, **Arch / CachyOS / Manjaro** y **openSUSE**, e instala o actualiza el cliente de escritorio de forma independiente (sin Docker ni `sudo`) con:

```bash
./install-desktop.sh      # instala ~/.local/bin/diablet-desktop y lanzador de escritorio
```

### Instalar como aplicación de escritorio o móvil (PWA)

Abre la URL HTTPS de Tailscale o `http://127.0.0.1:8080`.

- En **Chrome, Brave o Edge**, pulsa el icono de instalación de la barra de direcciones.
- En **Safari (iOS o macOS)**, elige *Compartir → Añadir a la pantalla de inicio / Añadir al Dock*.

En pantallas de hasta 860 px, Diablet se abre directamente en el chat. Puedes alternar entre el chat y el lienzo a pantalla completa, activar notificaciones mientras mantengas la conexión, usar **Android Web Share Target** (instala la PWA desde **Google Chrome** en Android para compartir fotos, texto o enlaces directamente desde el menú *Compartir* al compositor) y activar dictado **BYO Speech-to-Text** opcional (configura cualquier endpoint compatible con `/v1/audio/transcriptions` —en la nube o local vía `ALLOWED_PRIVATE_UPSTREAMS`— en **Inventario de modelos**; el botón de micrófono permanece oculto hasta configurarlo; *en escritorio Linux, los auriculares Bluetooth en perfil A2DP de audio no exponen micrófono, así que un micro dedicado por USB/USB-C o con dongle USB-C funciona mucho mejor que cambiar el Bluetooth a modo manos libres HFP*). El servidor conserva los turnos aunque bloquees el móvil o cierres la pestaña.

<p align="center">
  <img src="./docs/screenshot-mobile.png" alt="Vista móvil de Diablet como aplicación web progresiva" width="300">
</p>

---

## Seguridad y modelo de amenazas

Diablet aplica **aislamiento determinista mediante el sistema operativo y la red**. El agente ejecuta comandos sin pedir confirmación individual.

- **Qué protege.** `/config` (`auth.token`, `models.json`, `devices.json`) pertenece a `root:root` con permisos `0700` (`0600` para los archivos). Ni `bash` ni Chromium pueden acceder a él. El proxy `/preview/` no reenvía las credenciales del operador a las miniapps. El contenedor `diablet` usa una red Docker `internal: true` detrás de `diablet-gate` (`scratch`, `read_only`, `65534:65534`). El proxy bloquea con `HTTP 403` las direcciones de la LAN definidas en RFC 1918, Tailscale/CGNAT (`100.64.0.0/10`), el bucle local, los metadatos de la nube (`169.254.0.0/16`) y los intentos de reasignación de DNS a direcciones bloqueadas. *Configura los servicios del anfitrión para que escuchen en `127.0.0.1` y queden fuera de las direcciones de puerta de enlace de los puentes de Docker.* Puedes comprobar el aislamiento con `./scripts/verify_isolation.sh`.
- **Límites de la protección**
  - El agente ejecuta **`bash` de forma autónoma y tiene salida a Internet**. Las instrucciones maliciosas presentes en repositorios o sitios web pueden inducirlo a leer, modificar o enviar a un servidor público los datos accesibles en `/workspace` o `/projects`.
  - **Nunca montes `$HOME`, `~/.ssh`, `~/.aws` ni carpetas con secretos** en `PROJECTS_HOST_DIR` (`/projects`). Usa directorios exclusivos para `WORKSPACE_HOST_DIR` y `CONFIG_HOST_DIR`. Si los creas dentro del repositorio con otros nombres, exclúyelos de Git y del contexto de compilación de Docker mediante `.dockerignore`.
  - **Evita iniciar sesión en cuentas personales** desde el Chromium del agente. `bash` puede leer el perfil de `/workspace/.diablet/chromium`.
  - **Entorno aislado para un solo operador.** Todos los comandos `bash` comparten el mismo `AGENT_UID` dentro de un contenedor Docker que comparte el núcleo del anfitrión. No ofrece aislamiento entre usuarios ni las garantías de una máquina virtual para analizar malware.

Consulta el modelo de amenazas completo y las instrucciones para informar de vulnerabilidades en privado en [SECURITY.md](./SECURITY.md).

---

## Conceptos y flujos de trabajo

### Proyectos, sesiones paralelas, cola e intervención en directo

- **Repositorios de proyectos sin archivos adicionales.** Monta tus repositorios mediante `PROJECTS_HOST_DIR` → `/projects`. Diablet ejecuta `bash` en `$PROJECT_DIR`, incorpora automáticamente `AGENTS.md` y `DIABLET.md` del proyecto (hasta 16 KiB cada uno) y mantiene sus metadatos fuera de tus repositorios.
- **Hasta 3 sesiones simultáneas.** Ejecuta turnos independientes en paralelo, detén cada sesión con **PARAR** (`SIGKILL` al grupo de procesos), pon mensajes en cola por orden de llegada (FIFO) o pulsa **Intervenir** para añadir indicaciones antes del siguiente paso sin interrumpir el comando actual.
- **Modos Normal e Intenso y nivel de razonamiento.** Elige por sesión entre `Normal` (`prompt.txt`, rápido y económico para el uso diario) e `Intenso` (`prompt-b.txt`, añade 2 líneas de exploración adaptativa más profunda para auditorías o bugs difíciles a costa de más pasos y tokens). Los niveles se detectan a partir del modelo activo. Con `Auto` se omite el campo para que servidores como vLLM, SGLang o Z.ai puedan usar su configuración predeterminada.
- **Bifurcación, traslado, búsqueda (`Ctrl+K`), exportación, importación y puntos de recuperación de Git.** Crea una copia desde cualquier mensaje (opcionalmente en un nuevo árbol de trabajo de Git), mueve sesiones entre proyectos desde la barra lateral, abre enlaces `/preview/<puerto>/` en Canvas con un clic, busca en sesiones activas y archivadas, exporta e importa paquetes JSON portátiles y guarda puntos de recuperación o deshaz cambios por archivo en **Ctx → Git**.

### Herramientas de `.toolbox/` y comandos Markdown (`/commands`)

- Los scripts reutilizables que crea el agente se guardan en `$WORKSPACE/.toolbox/`. Un ejemplo sería una utilidad CDP sin dependencias. Si existe `$WORKSPACE/.toolbox/INDEX.md`, Diablet incorpora de forma segura hasta 4 KiB al prompt del sistema (`O_NOFOLLOW`) para que todos los modelos conozcan las herramientas disponibles.
- Los atajos del operador se guardan en `$WORKSPACE/.toolbox/commands/<name>.md` sin añadir tokens fijos al prompt del sistema. Al escribir `/name [args]`, la plantilla se expande en tu mensaje. El menú `/` muestra los comandos disponibles.
- **Moldea Diablet a tu medida sin plugins de UI:** Diablet evita deliberadamente plugins o JS de terceros dentro de `index.html` para mantener el origen autenticado del chat libre de riesgos de *supply chain* y XSS. En su lugar, amplíalo desde el lado Unix: añade paquetes con `EXTRA_APT_PACKAGES` (p. ej. `graphviz`), guarda scripts o comandos `/nombre` en `.toolbox/`, o pídele a Diablet que genere diagramas con `DIABLET_IMAGE:` o mini-apps interactivas aisladas en Canvas (`/preview/<puerto>/`).
- **Consejo para modelos pequeños o locales:** si un modelo local pequeño va justo en turnos autónomos abiertos, puedes crear un comando paso a paso en `$WORKSPACE/.toolbox/commands/` (por ejemplo `/step` o `/plan` pidiéndole un plan breve antes de ejecutar `bash`, con 0 tokens fijos cuando no se usa), fijar el razonamiento en `Low` (si lo soporta) y subir `SCOUT_MAX_TIMEOUT_SEC` si la inferencia local es más lenta.

### Subagente temporal (`scout`)

Delega el análisis de registros extensos, la lectura de varios archivos o una investigación concreta sin llenar el contexto de la sesión principal.

```bash
# Inside Diablet's bash tool:
scout --models
cat app.log | scout "summarize the root cause of all 5xx errors"
scout --model glm-5.3-flash --thinking low --project /projects/myapp --max-steps 8 "map all HTTP routes"
```

- Escribe **solo** la respuesta sintetizada en `stdout` y los errores en `stderr`.
- Admite hasta 2 ejecuciones simultáneas (`429`) y 15 pasos. El tiempo de espera predeterminado es de 300 s y el máximo de 900 s, ampliable hasta 3600 s mediante `SCOUT_MAX_TIMEOUT_SEC` para modelos locales más lentos. Intenta limitar la recursión a un nivel mediante `SO_PEERCRED`. El visor **Subagentes** permite seguir la ejecución en directo y detenerla con **PARAR**.
- Puedes elegir un modelo auxiliar más barato en **Inventario de modelos → Modelo predeterminado de los subagentes**. Los ahorros medidos oscilan entre el 30 % y el 55 % según [BENCHMARKS.md](./BENCHMARKS.md).

### Claves de dispositivo con permisos limitados, integración de tareas y cron opcional

En **Ctx → Claves** puedes crear claves revocables por proyecto sin exponer el inventario de modelos ni las rutas de administración. Diablet está pensado para un solo operador. Todos los comandos `bash` se ejecutan con el mismo `AGENT_UID` sin privilegios. Usa instancias y volúmenes separados para entornos que no deban confiar entre sí.

- El permiso `chat` permite crear y leer sesiones propias, subir archivos, conversar y detener las ejecuciones propias. Admite dispositivos y clientes de terminal ligeros.
- El permiso `tasks` permite enviar tareas asíncronas con `POST /api/tasks` a través de `scout` mediante el cliente Python sin dependencias.

```bash
printf '%s\n' 'Summarize recent git changes' | python3 scripts/diablet_task.py --url http://127.0.0.1:8080
```

En [scripts/diablet.crontab.example](./scripts/diablet.crontab.example) encontrarás una plantilla de cron que evita ejecuciones simultáneas mediante `flock`.

### Observabilidad opcional con Arize Phoenix (recomendado)

Nosotros usamos y recomendamos firmemente **[Arize Phoenix](https://github.com/Arize-ai/phoenix)** para auditar trazas reales del agente, recuentos de tokens, tasas de acierto de caché KV y curación de `.toolbox/` — **un enorme *kudos* a los desarrolladores de Arize Phoenix por crear una herramienta de observabilidad autoalojada tan limpia**. Si `PHOENIX_URL` está vacío, `tracer.go` permanece inactivo; para activarlo:

```bash
# Enable (UI at http://127.0.0.1:6006, private write-only Unix socket for Diablet)
PHOENIX_URL=unix:///run/gate/phoenix.sock PHOENIX_PROJECT=diablet \
  docker compose --profile observability up -d

# Disable and return to zero overhead
docker compose --profile observability stop phoenix
PHOENIX_URL= docker compose up -d diablet
```

> **Privacidad.** Al activar Phoenix, se guardan los prompts completos, los comandos de `bash` y las salidas de herramientas en `./phoenix-data`. Su interfaz escucha en `127.0.0.1:6006` con `PHOENIX_ENABLE_AUTH=false`. Mantén el puerto `6006` limitado al bucle local y trata `./phoenix-data` como información sensible.
>
> **Modo «Sin trazas» y purga por sesión.** Si usas Diablet con Arize Phoenix activo y necesitas una sesión confidencial, activa **Sin trazas** (`no_trace`) en el pie del compositor: evita enviar spans a Phoenix en esa sesión y en sus subagentes `scout` (y tampoco guarda logs `.diablet/scouts/*.jsonl` en disco, incluso si Phoenix está apagado). Al eliminar una sesión, marca **Purgar artefactos locales exclusivos** (`DELETE /api/sessions/{id}?purge=1`) para borrar al instante sus backups de compactación, logs de `bash`, imágenes, adjuntos y logs de `scout` exclusivos sin tocar archivos compartidos con `/fork`. Ninguna de las dos opciones borra archivos creados por `bash` en `/projects`/`work/`, caché de Chromium, peticiones a proveedores en la nube ni trazas ya enviadas a Phoenix antes de activar **Sin trazas**.

---

## Desarrollo local sin Docker

> **Advertencia.** Ejecutar `go run ./cmd/diablet` directamente en el anfitrión **no ofrece aislamiento de contenedor, UID ni red**. Los comandos de `bash` tienen los permisos de tu usuario y `DIABLET_DEV_NO_AUTH=1` desactiva la autenticación si no hay una clave configurada. Reserva este modo para desarrollo local en directorios de prueba de confianza.

Requiere Go 1.22 o posterior.

```bash
export API_BASE_URL="https://api.openai.com/v1"
export API_KEY="sk-..."
export MODEL="gpt-4o-mini"
export WORKSPACE_DIR="/tmp/diablet-dev/workspace"
export MODELS_FILE="/tmp/diablet-dev/models.json"
export SCOUT_SOCK="/tmp/diablet-dev/scout.sock"
export DIABLET_DEV_NO_AUTH=1   # local dev only, when no auth.token exists

go run ./cmd/diablet
```

---

## Variables de entorno

| Variable | Valor predeterminado | Descripción |
| :--- | :--- | :--- |
| `DIABLET_PORT` | `8080` | Puerto local que publica `diablet-gate` en `127.0.0.1` |
| `DIABLET_AUTH_TOKEN` | *(generada automáticamente)* | Clave maestra inicial opcional (en `/config/auth.token` con permisos `0600`) |
| `ALLOWED_PRIVATE_UPSTREAMS` | *(vacío)* | Lista de direcciones `host:port` separadas por comas para permitir el acceso a modelos locales mediante `diablet-gate:3128` |
| `WORKSPACE_HOST_DIR` | `./workspace` | Directorio del anfitrión montado en `/workspace` dentro de Docker |
| `CONFIG_HOST_DIR` | `./config` | Directorio del anfitrión (`0700`) montado en `/config` para secretos e inventario |
| `PROJECTS_HOST_DIR` | `./projects` | Directorio del anfitrión montado en `/projects` dentro de Docker. Nunca montes `$HOME` |
| `AGENT_UID` / `AGENT_GID` | `1000` / `1000` | UID/GID de `bash` y Chromium en modo headless |
| `MEM_LIMIT` / `CPU_LIMIT` / `PIDS_LIMIT` | `4g` / `2.0` / `512` | Límites de memoria, CPU y procesos/hilos del contenedor |
| `API_BASE_URL` / `API_KEY` / `MODEL` | OpenAI / *(vacío)* / `gpt-4o-mini` | Perfil inicial si todavía no existe `/config/models.json` |
| `CHAT_MAX_STEPS` | `100` | Máximo de pasos por turno o continuación (`1..10000`) |
| `CHAT_MAX_SECONDS` | `0` | Límite opcional de tiempo por turno (`0` lo desactiva) |
| `CHAT_MAX_TOKENS` | `0` | Presupuesto opcional de tokens por turno (`0` lo desactiva) |
| `CHAT_MAX_COST_USD` | `0` | Límite opcional de coste estimado en USD por turno (`0` lo desactiva) |
| `LLM_IDLE_SECONDS` | `120` | Tiempo máximo de inactividad del flujo por llamada al modelo |
| `SCOUT_MAX_TIMEOUT_SEC` | `900` | Tiempo máximo de espera en segundos para `scout` (tope de `3600`, útil para modelos locales) |
| `PROMPT_HOST_FILE` | `./prompt.txt` | Prompt personalizado opcional para el modo Normal, montado en `/app/prompt.txt` como solo lectura |
| `PHOENIX_URL` / `PHOENIX_PROJECT` | *(vacío)* / `diablet` | Envío opcional de trazas a Arize Phoenix (`unix:///run/gate/phoenix.sock`) |
| `DIABLET_DEV_NO_AUTH` | *(vacío)* | Solo para desarrollo local sin Docker. El valor `1` desactiva la autenticación si no existe `auth.token` |

---

## Pruebas, auditoría de aislamiento y evaluación de rendimiento

```bash
# Go unit + E2E suite with race detector (0 dependencies)
go vet ./cmd/diablet ./cmd/gate ./cmd/scout ./cmd/desktop-tab ./cmd/desktop-term ./internal/desktop
CGO_ENABLED=0 go vet ./cmd/desktop
go test -count=1 -shuffle=on -race ./cmd/diablet ./cmd/gate ./cmd/scout ./cmd/desktop-tab ./cmd/desktop-term ./internal/desktop
CGO_ENABLED=0 go test -count=1 -shuffle=on ./cmd/desktop

# Python stdlib tests for scripts and isolation
python3 -m unittest scripts.test_diablet_task scripts.test_workspace_snapshot scripts.test_isolation

# Live container isolation audit (9 checks, read-only)
./scripts/verify_isolation.sh
```

### Resultados destacados

| Evaluación | Resultado |
| :--- | :--- |
| **Serie SOTA de 6 tareas con evaluación a ciegas (`eval/suite_sota.py`)** | **6/6 superadas** · `306k` tokens de entrada frente a `654k–1.14M` en entornos con varias herramientas (reducción del coste del 18 % al 43 %) |
| **Afinidad de caché KV en OpenAI Responses API (`gpt-6.3-astra`)** | **91,9–93,1 % de aciertos** por paso posterior al primero (4 de 4 con aciertos, 0 fallos, frente al 3,5 % inicial) |
| **Recuperación ante desbordamiento de contexto (límite estricto de 14k)** | **24/24 datos conservados** frente a 0/24 con bloqueo en la prueba de referencia (91 % menos de tokens por recuperación) |
| **Delegación a un modelo económico mediante `scout` (corpus semántico de 168,6 KB)** | **16/16 superadas** · reducción del contexto máximo del modelo principal del 53,6 % al 81,0 % y del coste total del 29,7 % al 55,5 % |

Consulta la metodología completa y los comandos para reproducir las pruebas en [BENCHMARKS.md](./BENCHMARKS.md).

---

## Contribuciones, créditos y licencia

> **Desarrollo activo. ¡Tu ayuda y tus comentarios son bienvenidos!** Diablet es un proyecto independiente en desarrollo activo. Agradecemos los informes de errores, revisiones de seguridad, resultados de pruebas con otros modelos locales o en la nube, correcciones de documentación y solicitudes de incorporación de cambios. Puedes abrir una incidencia para compartir impresiones, explicar qué te ha resultado difícil o proponer ideas.

- **Contribuciones.** Puedes enviar directamente correcciones de errores y mejoras de seguridad mediante una pull request. Para proponer funciones nuevas, abre primero una incidencia. Así mantenemos los cambios alineados con las cuatro invariantes y con *The Bitter Lesson*. Consulta [CONTRIBUTING.md](./CONTRIBUTING.md), [CODE_OF_CONDUCT.md](./CODE_OF_CONDUCT.md) y [SECURITY.md](./SECURITY.md).
- **Inspiración arquitectónica.** **[The Bitter Lesson](http://www.incompleteideas.net/IncIdeas/BitterLesson.html)** de Rich Sutton y **[FreeHand](https://github.com/microsoft/FreeHand)** de Microsoft Research.
- **Kudos de observabilidad.** Muchas gracias al equipo y colaboradores de **[Arize Phoenix](https://github.com/Arize-ai/phoenix)**: los benchmarks empíricos de Diablet, la depuración de caché KV y la curación de `.toolbox/` se apoyan directamente en Phoenix, y lo recomendamos al 100 %.
- **Kudos de inferencia local y modelos abiertos.** Muchas gracias a **[Tintero](https://github.com/GodGMN/tintero)** y **[Qwen4-35B-A3B-Cyber-GGUF](https://huggingface.co/sergiogmn/Qwen4-35B-A3B-Cyber-GGUF)** (de **sergiogmn / GodGMN**) y a **[llama.cpp](https://github.com/ggml-org/llama.cpp)**: la pila de inferencia local open-source que usamos a diario con Diablet para sesiones rápidas y privadas en hardware doméstico.
- **Base open-source.** Construido sobre Go, Docker y Chromium, con el cliente nativo opcional para Linux apoyado en GTK3, **[WebKitGTK](https://webkitgtk.org/)** y **[VTE](https://gitlab.gnome.org/GNOME/vte)**.
- **Licencia.** [Licencia MIT](./LICENSE).
