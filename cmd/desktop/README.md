# Diablet Desktop (Linux)

Desde la raíz del repo, en Debian 13 con Go y un compilador C:

```sh
sudo apt install libgtk-3-dev libwebkit2gtk-4.1-dev libvte-2.91-dev pkg-config
go build -o diablet-desktop ./cmd/desktop
./diablet-desktop
```

El diálogo inicial guarda `server_url`, `token` y `start_url` en
`~/.config/diablet-desktop/config.json` (0600). Precedencia: `--url`, `--token`,
`--start-url` > `DIABLET_URL`, `DIABLET_AUTH_TOKEN` > archivo. Usa el origen
HTTPS de confianza sin ruta (HTTP solo para pruebas locales). Evita `--token`
en equipos compartidos: los argumentos pueden verse en la lista de procesos.
El chat se desbloquea en su propia página; el puente no inyecta el token.
Los perfiles `chat/` y `browser/` están separados en `~/.local/share/diablet-desktop/`.

## Terminales locales

El panel empieza plegado. **Terminal** o `Ctrl+J` lo muestra u oculta sin
interrumpir los procesos. Si no quedan pestañas, al abrirlo se inicia el primer
preset. Cada botón `+ nombre` abre otra pestaña. `×` cierra la pestaña; al
terminar el proceso se cierra sola. Al cerrar la última se pliega el panel.
Arrastra los separadores para ajustar la altura de la terminal y el ancho del
navegador.

Pulsa **⚙** a la derecha de los botones `+ nombre` para gestionar los presets.
En **Terminal presets**, escribe un **Name** único y un **Command** (por
ejemplo, `ssh user@host`) y pulsa **Add**. Deja **Command** vacío para usar
tu shell local. Para eliminar un preset, pulsa `×` en su fila. Si eliminas el
último, se restaura `Local`. Los cambios se guardan en tu equipo y actualizan
los botones al instante, sin reiniciar ni cerrar las pestañas abiertas.

Usa comillas simples o dobles para agrupar argumentos, por ejemplo
`ssh -i "mi clave" user@host`. Fuera de las comillas simples, `\` hace que
el carácter siguiente sea literal. No se expanden variables ni comodines, y
`|` y `>` se pasan al programa como argumentos, no como operadores de shell.
El puente no puede crear, modificar, eliminar ni lanzar presets.

**Opción avanzada:** también puedes editar `terminals` en `config.json`
con el cliente cerrado. Ejemplo:

```json
{
  "server_url": "https://diablet.example.org",
  "token": "REEMPLAZAR",
  "start_url": "about:blank",
  "terminals": [
    {"name": "Local", "cmd": []},
    {"name": "Python", "cmd": ["/usr/bin/python3", "-i"]}
  ]
}
```

Sin `terminals` o con una lista vacía se usa solo `Local`. Un `cmd` vacío
abre `$SHELL` o, en su defecto, `/bin/bash`. En otro caso, cada elemento de
`cmd` es un argumento literal, sin shell intermedia. Los procesos se inician
en `$HOME` **en tu PC**, con tus permisos, no dentro del contenedor. Utiliza
solo presets de confianza. Ni WebKit ni VTE heredan `DIABLET_AUTH_TOKEN`.

## Favoritos del navegador

En la barra de navegación, entre la barra de URL y `+`, hay dos controles:

- **☆ / ★** guarda o quita la página activa. Se desactiva en `about:blank` y en
  URLs que no son `http(s)`. El nombre sale del título de la pestaña (o del host
  si no tiene título).
- **▾** despliega los favoritos guardados. Un clic abre la página en la pestaña
  activa; clic central la abre en una pestaña nueva; `×` la elimina al instante.
  La lista se desplaza si crece y muestra *No bookmarks yet* si está vacía.

Los favoritos se guardan en `bookmarks` dentro de `config.json` (mismo archivo
y permisos `0600` que el resto; `server_url`, `token`, `start_url`, `terminals`
y cualquier otra clave del archivo se preservan). Solo se admiten URLs
`http://` o `https://` con host, sin duplicados exactos. El puente de
compartición no puede leerlos ni modificarlos.

```json
{
  "bookmarks": [
    {"name": "Docs", "url": "https://docs.ejemplo.org/"},
    {"name": "Local", "url": "http://127.0.0.1:8080/"}
  ]
}
```

## Pegar capturas en el chat

Con el foco en el chat, **Ctrl+V** pega texto con normalidad; si el portapapeles
solo contiene una imagen (por ejemplo, un recorte de pantalla), se convierte a
PNG en memoria (máximo 10 MiB) y se envía al composer como
`screenshot-AAAAMMDD-HHMMSS.png`, igual que si la arrastraras. No afecta al
navegador derecho ni a la terminal.

## Atajos

- `Ctrl+B` / `Ctrl+J`: mostrar u ocultar el navegador / la terminal.
- Fuera de VTE: `Ctrl+T` / `Ctrl+W` abre / cierra una pestaña del navegador;
  `Ctrl++`, `Ctrl+-` y `Ctrl+0` ajustan o restablecen su zoom.
- En VTE: `Ctrl+Shift+C` copia texto, `Ctrl+Shift+V` pega y `Ctrl+Shift+W`
  cierra la pestaña. `Ctrl+Shift++`, `Ctrl+Shift+-` y `Ctrl+Shift+0` ajustan
  o restablecen el tamaño de letra. `Ctrl+C`, `Ctrl+D`, `Ctrl+W` y `Ctrl+T`
  siguen llegando al programa de la terminal.

## Privacidad

Los dos interruptores superiores son independientes y empiezan en **OFF**.
**Plegar un panel no desactiva la compartición.** En **ON**, los procesos con
acceso al socket de Scout pueden leer lo siguiente, incluso al cambiar de pestaña:

- **Share tab**: `desktop-tab` lee URL, título, texto o una captura visible
  de la pestaña activa del navegador. No incluye el chat ni la terminal.
- **Share term**: `desktop-term` lee el título y el texto de la terminal activa
  hasta la fila del cursor, incluida la salida reciente anterior a la pantalla
  (unas 500 líneas; máximo 128 KiB de texto). `--json` devuelve JSON y
  `--lines N` recorta localmente el resultado a las últimas N líneas.

La salida puede contener claves, comandos o datos privados, también del historial
previo a activar el interruptor. Desactiva **Share term** antes de trabajar con
secretos. El puente es de solo lectura: no permite enviar teclas, pegar texto,
abrir pestañas ni ejecutar comandos. Al apagar ambos interruptores se desconecta;
si otro escritorio sustituye la conexión, ambos vuelven a **OFF**.
