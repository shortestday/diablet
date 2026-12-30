//go:build linux && cgo

#include <gtk/gtk.h>
#include <vte/vte.h>
#include <webkit2/webkit2.h>
#include "_cgo_export.h"

// Single-window UI state, accessed only on the GTK thread.
static GtkPaned *paned;
static GtkWidget *panel;
static GtkNotebook *tabs;
static GtkEntry *address;
static GtkToggleButton *share_tab, *share_term;
static GtkToggleButton *control_tab;
static GtkWidget *nav_bar;
static GtkPaned *vertical;
static GtkWidget *term_panel;
static GtkNotebook *term_tabs;
static GPtrArray *presets;
static GtkBox *preset_buttons;
static int term_height = 320;
static WebKitWebContext *browser;
static int split = 720;
static WebKitWebView *chat_view;
static GPtrArray *bookmarks;
static GtkWidget *bookmark_popover, *bookmark_list;
static GtkButton *star;
static GtkWidget *browser_btn, *term_btn;
static GtkWindow *main_win;
static GtkHeaderBar *main_header;
static uintptr_t bookmark_handle;

static const char OBSIDIAN_CSS[] =
    "window, dialog { background-color: #111110; color: #faf7f2; }"
    "headerbar { background-color: #111110; background-image: none; color: #faf7f2;"
    "  border-bottom: 1px solid rgba(250,242,228,0.10); box-shadow: none; min-height: 36px; padding: 2px 8px; }"
    "headerbar .title { color: #e2dfda; font-weight: 600; }"
    "headerbar button.titlebutton { background-color: transparent; border-color: transparent; color: #b0aba5; padding: 2px 6px; }"
    "headerbar button.titlebutton:hover { background-color: #2b2927; color: #faf7f2; }"
    "button { background-color: #191817; background-image: none; color: #e2dfda;"
    "  border: 1px solid rgba(250,242,228,0.11); border-radius: 7px; box-shadow: none;"
    "  padding: 3px 9px; min-height: 24px; min-width: 24px; text-shadow: none; }"
    "button:hover { background-color: #2b2927; color: #faf7f2; border-color: rgba(250,242,228,0.22); }"
    "button:active, button:checked { background-color: #2b2927; color: #faf7f2; }"
    "button:disabled { color: #5f5a55; border-color: transparent; }"
    "button.flat { background-color: transparent; border-color: transparent; color: #c3beb7; }"
    "button.flat:hover { background-color: #211f1e; color: #faf7f2; }"
    "button.panel-on { background-color: rgba(255,128,83,0.14); border-color: rgba(255,128,83,0.45); color: #ffa27c; }"
    "button.panel-on:hover { background-color: rgba(255,128,83,0.22); color: #faf7f2; }"
    "button.star-saved { color: #ff8053; }"
    "button.destructive-action, button.destructive-action:checked {"
    "  background-color: rgba(220,58,46,0.24); border-color: #ff6b6b; color: #ffd4d4; font-weight: 600; }"
    "button.destructive-action:hover { background-color: rgba(220,58,46,0.36); color: #ffffff; }"
    ".diablet-nav { background-color: #141312; border-bottom: 1px solid rgba(250,242,228,0.09); padding: 4px 6px; }"
    "button.control-on:checked { background-color: #b63822; color: white; border-color: #ff8053; }"
    ".diablet-nav.control-on { background-color: #40231d; border-bottom-color: #ff8053; }"
    ".diablet-term-bar { background-color: #141312; border-top: 1px solid rgba(250,242,228,0.14);"
    "  border-bottom: 1px solid rgba(250,242,228,0.08); padding: 4px 8px; }"
    ".diablet-term-bar button.preset-chip { background-color: #1b1918; color: #c3beb7;"
    "  border: 1px solid rgba(250,242,228,0.12); border-radius: 99px; padding: 1px 10px; min-height: 22px; font-size: 12px; }"
    ".diablet-term-bar button.preset-chip:hover { color: #ffa27c; background-color: rgba(255,128,83,0.14); border-color: rgba(255,128,83,0.45); }"
    ".diablet-term-tabs > header { background-color: #0d0d0c; border-bottom: 1px solid rgba(250,242,228,0.08); padding: 3px 6px 0 6px; }"
    ".diablet-term-tabs > header > tabs > tab { background-color: #141312; color: #8f8982;"
    "  border: 1px solid rgba(250,242,228,0.07); border-bottom: 2px solid transparent; border-radius: 7px 7px 0 0;"
    "  margin: 0 3px 0 0; padding: 3px 10px; min-height: 26px; }"
    ".diablet-term-tabs > header > tabs > tab:hover { color: #e2dfda; background-color: #1b1918; }"
    ".diablet-term-tabs > header > tabs > tab:checked { color: #faf7f2; background-color: #211f1e; font-weight: 600;"
    "  border-color: rgba(255,128,83,0.32); border-bottom: 2px solid #ff8053; }"
    ".term-dot { color: #5c5752; font-size: 9px; padding-right: 2px; }"
    ".diablet-term-tabs > header > tabs > tab:checked .term-dot { color: #ff8053; }"
    "entry { background-color: #111110; background-image: none; color: #faf7f2; caret-color: #ff8053;"
    "  border: 1px solid rgba(250,242,228,0.12); border-radius: 7px; box-shadow: none; padding: 3px 9px; min-height: 26px; }"
    "entry:focus { border-color: #ff8053; box-shadow: inset 0 0 0 1px rgba(255,128,83,0.25); }"
    "notebook { background-color: #111110; border: none; }"
    "notebook > header { background-color: #141312; border-color: rgba(250,242,228,0.09); box-shadow: none; padding: 0; }"
    "notebook > header > tabs > tab { background-color: transparent; background-image: none; color: #b0aba5;"
    "  border: none; border-bottom: 2px solid transparent; box-shadow: none; padding: 4px 8px; min-height: 26px; }"
    "notebook > header > tabs > tab:hover { color: #e2dfda; background-color: rgba(255,248,240,0.04); }"
    "notebook > header > tabs > tab:checked { color: #faf7f2; background-color: #191817;"
    "  border-bottom: 2px solid #ff8053; box-shadow: none; }"
    "notebook > header > tabs > tab button { padding: 0 3px; min-height: 18px; min-width: 18px; border-radius: 4px; }"
    "paned > separator { background-color: rgba(250,242,228,0.10); background-image: none; min-width: 2px; min-height: 2px; }"
    "popover, popover.background { background-color: #191817; color: #faf7f2;"
    "  border: 1px solid rgba(250,242,228,0.16); border-radius: 10px; box-shadow: 0 10px 28px rgba(0,0,0,0.55); }"
    "scrolledwindow, viewport { background-color: transparent; border-color: rgba(250,242,228,0.10); }"
    "list, list row { background-color: transparent; color: #e2dfda; }"
    "list row:hover { background-color: rgba(255,248,240,0.05); border-radius: 6px; }"
    "scrollbar { background-color: transparent; border: none; }"
    "scrollbar slider { background-color: rgba(250,242,228,0.20); border-radius: 99px; min-width: 5px; min-height: 5px; }"
    "scrollbar slider:hover { background-color: rgba(255,128,83,0.45); }"
    ".dim-label { color: #8f8982; }"
    ".error { color: #ff9897; }";

static void set_class(GtkWidget *w, const char *cls, gboolean on) {
    if (!w) return;
    GtkStyleContext *ctx = gtk_widget_get_style_context(w);
    if (on) gtk_style_context_add_class(ctx, cls);
    else gtk_style_context_remove_class(ctx, cls);
}

static void apply_theme(void) {
    GtkSettings *settings = gtk_settings_get_default();
    if (settings) g_object_set(settings, "gtk-application-prefer-dark-theme", TRUE, NULL);
    GdkScreen *screen = gdk_screen_get_default();
    if (!screen) return;
    GtkCssProvider *css = gtk_css_provider_new();
    gtk_css_provider_load_from_data(css, OBSIDIAN_CSS, -1, NULL);
    gtk_style_context_add_provider_for_screen(screen, GTK_STYLE_PROVIDER(css), GTK_STYLE_PROVIDER_PRIORITY_APPLICATION);
    g_object_unref(css);
}

int desktop_init(void) {
    g_set_prgname("diablet-desktop");
    int ok = gtk_init_check(NULL, NULL);
    if (ok) apply_theme();
    return ok;
}

int desktop_configure(char **url, char **token) {
    GtkWidget *dialog = gtk_dialog_new_with_buttons("Diablet", NULL, GTK_DIALOG_MODAL,
        "Cancel", GTK_RESPONSE_CANCEL, "Save", GTK_RESPONSE_OK, NULL);
    GtkBox *box = GTK_BOX(gtk_dialog_get_content_area(GTK_DIALOG(dialog)));
    gtk_container_set_border_width(GTK_CONTAINER(box), 16);
    gtk_box_set_spacing(box, 6);
    GtkWidget *fields[] = {gtk_entry_new(), gtk_entry_new()};
    gtk_entry_set_visibility(GTK_ENTRY(fields[1]), FALSE);
    for (int i = 0; i < 2; i++) {
        GtkEntry *entry = GTK_ENTRY(fields[i]);
        gtk_entry_set_text(entry, i ? *token : *url);
        gtk_entry_set_width_chars(entry, 44);
        gtk_entry_set_activates_default(entry, TRUE);
        gtk_container_add(GTK_CONTAINER(box), gtk_label_new(i ? "Master key (from ./install.sh or: docker exec diablet cat /config/auth.token)" : "Server URL (e.g. http://127.0.0.1:8080 or https://...)"));
        gtk_container_add(GTK_CONTAINER(box), fields[i]);
    }
    gtk_dialog_set_default_response(GTK_DIALOG(dialog), GTK_RESPONSE_OK);
    gtk_widget_show_all(dialog);
    int ok = gtk_dialog_run(GTK_DIALOG(dialog)) == GTK_RESPONSE_OK;
    if (ok) {
        *url = g_strdup(gtk_entry_get_text(GTK_ENTRY(fields[0])));
        *token = g_strdup(gtk_entry_get_text(GTK_ENTRY(fields[1])));
    }
    gtk_widget_destroy(dialog);
    return ok;
}

static WebKitWebContext *profile(const char *name) {
    g_autofree char *dir = g_build_filename(g_get_home_dir(), ".local", "share", "diablet-desktop", name, NULL);
    g_autofree char *cache = g_build_filename(dir, "cache", NULL);
    g_autofree char *cookies = g_build_filename(dir, "cookies.sqlite", NULL);
    g_mkdir_with_parents(dir, 0700);
    WebKitWebsiteDataManager *data = webkit_website_data_manager_new(
        "base-data-directory", dir, "base-cache-directory", cache, NULL);
    WebKitWebContext *ctx = webkit_web_context_new_with_website_data_manager(data);
    g_object_unref(data);
    webkit_web_context_set_sandbox_enabled(ctx, TRUE);
    webkit_cookie_manager_set_persistent_storage(webkit_web_context_get_cookie_manager(ctx),
        cookies, WEBKIT_COOKIE_PERSISTENT_STORAGE_SQLITE);
    return ctx;
}

static WebKitWebView *active(void) {
    int i = gtk_notebook_get_current_page(tabs);
    return i < 0 ? NULL : WEBKIT_WEB_VIEW(gtk_notebook_get_nth_page(tabs, i));
}

static void set_control_off(void) {
    gtk_toggle_button_set_active(control_tab, FALSE);
}

static void show_panel(gboolean visible) {
    if (!visible) set_control_off();
    if (visible == gtk_widget_get_visible(panel)) return;
    if (visible) {
        gtk_widget_show(panel);
        gtk_paned_set_position(paned, split);
    } else {
        split = gtk_paned_get_position(paned);
        gtk_widget_hide(panel);
    }
    set_class(browser_btn, "panel-on", visible);
}

static void toggle_panel(GtkButton *button, gpointer data) {
    show_panel(!gtk_widget_get_visible(panel));
}

static gboolean web_uri(const char *uri) {
    return uri && (g_str_has_prefix(uri, "http://") || g_str_has_prefix(uri, "https://"));
}

static void set_bg(WebKitWebView *view, const char *color) {
    GdkRGBA rgba;
    gdk_rgba_parse(&rgba, color);
    webkit_web_view_set_background_color(view, &rgba);
}

// Dark for the chat and for about:blank (no white flash on a new tab), light
// for every real page: WebKit error pages, .txt files and CSS-less HTML all
// draw black text and were unreadable on the dark background.
static void sync_bg(WebKitWebView *view, GParamSpec *prop, gpointer data) {
    set_bg(view, web_uri(webkit_web_view_get_uri(view)) ? "#ffffff" : "#0d0d0c");
}

static void update_star(void) {
    if (!star) return;
    WebKitWebView *view = active();
    const char *uri = view ? webkit_web_view_get_uri(view) : NULL;
    gboolean saved = FALSE;
    if (web_uri(uri)) {
        for (guint i = 0; bookmarks && i < bookmarks->len; i++) {
            if (g_str_equal(((char **)g_ptr_array_index(bookmarks, i))[1], uri)) { saved = TRUE; break; }
        }
    }
    gtk_button_set_label(star, saved ? "★" : "☆");
    set_class(GTK_WIDGET(star), "star-saved", saved);
    gtk_widget_set_sensitive(GTK_WIDGET(star), web_uri(uri));
    gtk_widget_set_tooltip_text(GTK_WIDGET(star), saved ? "Remove bookmark" : "Bookmark this page");
}

static void sync_uri(WebKitWebView *view, GParamSpec *prop, gpointer data) {
    if (!view || view != active()) return;
    const char *uri = webkit_web_view_get_uri(view);
    gtk_entry_set_text(address, uri && !g_str_equal(uri, "about:blank") ? uri : "");
    update_star();
}

static void switch_tab(GtkNotebook *book, GtkWidget *page, guint index, gpointer data) {
    // Before GtkNotebook's default handler the previous page is still current.
    WebKitWebView *old = active();
    if (old && old != WEBKIT_WEB_VIEW(page)) set_control_off();
}

static void switched_tab(GtkNotebook *book, GtkWidget *page, guint index, gpointer data) {
    sync_uri(WEBKIT_WEB_VIEW(page), NULL, NULL);
}

static void update_title(WebKitWebView *view, GParamSpec *prop, GtkLabel *label) {
    const char *title = webkit_web_view_get_title(view);
    gtk_label_set_text(label, title && *title ? title : "New tab");
}

static void open_tab(const char *url);

static void close_tab(WebKitWebView *view, gpointer data) {
    int i = gtk_notebook_page_num(tabs, GTK_WIDGET(view));
    if (i < 0) return;
    if (view == active()) set_control_off();
    gtk_notebook_remove_page(tabs, i);
    if (!gtk_notebook_get_n_pages(tabs)) open_tab("about:blank");
}

static void attach_tab(WebKitWebView *view, gpointer data);

// Related views are allowed only within the browser profile. Wait for
// ready-to-show before mapping the new view, as required by WebKit.
static GtkWidget *popup(WebKitWebView *source, WebKitNavigationAction *action, gpointer data) {
    GtkWidget *child = webkit_web_view_new_with_related_view(source);
    g_signal_connect(child, "ready-to-show", G_CALLBACK(attach_tab), NULL);
    return child;
}

static GtkWidget *tab_header(GtkWidget *label, GtkWidget *target, GCallback cb) {
    GtkWidget *header = gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 4);
    GtkWidget *close = gtk_button_new_with_label("×");
    gtk_button_set_relief(GTK_BUTTON(close), GTK_RELIEF_NONE);
    gtk_label_set_ellipsize(GTK_LABEL(label), PANGO_ELLIPSIZE_END);
    gtk_label_set_width_chars(GTK_LABEL(label), 14);
    gtk_label_set_max_width_chars(GTK_LABEL(label), 18);
    gtk_container_add(GTK_CONTAINER(header), label);
    gtk_container_add(GTK_CONTAINER(header), close);
    gtk_widget_show_all(header);
    g_signal_connect_object(close, "clicked", cb, target, G_CONNECT_SWAPPED);
    return header;
}

static const char NEW_TAB_HTML[] =
    "<!doctype html><html lang='en'><head><meta charset='utf-8'><title>New tab</title><style>"
    "html,body{margin:0;height:100%;background:#0d0d0c;color:#e8e3dc;font-family:system-ui,-apple-system,sans-serif;"
    "background-image:radial-gradient(rgba(255,255,255,.07) 1px,transparent 1px);background-size:24px 24px;"
    "display:flex;align-items:center;justify-content:center;text-align:center;user-select:none}"
    ".box{max-width:420px;padding:32px}"
    ".kicker{color:#9a9186;font-size:13px;letter-spacing:.08em;text-transform:uppercase;margin:14px 0 6px}"
    "h1{margin:0 0 12px;font-size:22px;font-weight:650;color:#f5f0e8}"
    "p{margin:0 0 8px;font-size:14px;line-height:1.55;color:#9a9186}"
    "kbd{background:#1b1917;border:1px solid #302c28;border-radius:5px;padding:1px 6px;"
    "font-family:ui-monospace,monospace;font-size:12px;color:#e8e3dc}"
    "</style></head><body><div class='box'>"
    "<svg width='76' height='60' viewBox='0 0 76 60' fill='none' aria-hidden='true'>"
    "<rect x='4' y='4' width='48' height='34' rx='6' stroke='#5c554d' stroke-width='2' fill='#171513'/>"
    "<rect x='16' y='13' width='48' height='34' rx='6' stroke='#787066' stroke-width='2' fill='#1c1917'/>"
    "<circle cx='23' cy='20' r='1.5' fill='#787066'/><circle cx='28' cy='20' r='1.5' fill='#787066'/><circle cx='33' cy='20' r='1.5' fill='#787066'/>"
    "<line x1='16' y1='25' x2='64' y2='25' stroke='#3a3530' stroke-width='1.5'/>"
    "<line x1='24' y1='32' x2='44' y2='32' stroke='#5c554d' stroke-width='2' stroke-linecap='round'/>"
    "<line x1='24' y1='38' x2='38' y2='38' stroke='#5c554d' stroke-width='2' stroke-linecap='round'/>"
    "<path d='M48 34 L54 53 L58 46 L66 44 Z' fill='#1c1917' stroke='#ea5b2e' stroke-width='2' stroke-linejoin='round'/>"
    "</svg>"
    "<div class='kicker'>Browser</div>"
    "<h1>Native isolated web pane</h1>"
    "<p>Type a URL above or open a link from the chat.</p>"
    "<p><kbd>Ctrl+T</kbd> new tab &middot; <kbd>Ctrl+B</kbd> hide &middot; <kbd>Share tab</kbd> lets the agent read this tab</p>"
    "</div></body></html>";

static gboolean scroll_zoom(GtkWidget *widget, GdkEventScroll *event, gpointer data) {
    if (!(event->state & GDK_CONTROL_MASK)) return FALSE;
    double delta = 0;
    if (event->direction == GDK_SCROLL_UP) delta = 0.1;
    else if (event->direction == GDK_SCROLL_DOWN) delta = -0.1;
    else if (event->direction == GDK_SCROLL_SMOOTH && event->delta_y != 0) delta = event->delta_y < 0 ? 0.1 : -0.1;
    else return FALSE;
    WebKitWebView *view = WEBKIT_WEB_VIEW(widget);
    webkit_web_view_set_zoom_level(view, CLAMP(webkit_web_view_get_zoom_level(view) + delta, 0.3, 5.0));
    return TRUE;
}

static void toggle_inspector(WebKitWebView *view) {
    if (!view) return;
    WebKitWebInspector *insp = webkit_web_view_get_inspector(view);
    if (webkit_web_inspector_get_web_view(insp)) webkit_web_inspector_close(insp);
    else webkit_web_inspector_show(insp);
}

static void attach_tab(WebKitWebView *view, gpointer data) {
    // Keep the named world alive between calls. Without a registered
    // world WebKit can discard the private element map after each call.
    WebKitUserContentManager *manager = webkit_web_view_get_user_content_manager(view);
    if (!g_object_get_data(G_OBJECT(manager), "diablet-read")) {
        WebKitUserScript *anchor = webkit_user_script_new_for_world("void 0;",
            WEBKIT_USER_CONTENT_INJECT_TOP_FRAME, WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START,
            "diablet-read", NULL, NULL);
        webkit_user_content_manager_add_script(manager, anchor);
        webkit_user_script_unref(anchor);
        g_object_set_data(G_OBJECT(manager), "diablet-read", GINT_TO_POINTER(1));
    }
    // Web content must never hide the native sharing indicator.
    WebKitSettings *settings = webkit_web_view_get_settings(view);
    webkit_settings_set_enable_fullscreen(settings, FALSE);
    webkit_settings_set_enable_developer_extras(settings, TRUE);
    set_bg(view, "#0d0d0c"); // until navigate()/sync_bg decide otherwise
    GtkWidget *label = gtk_label_new("New tab");
    GtkWidget *header = tab_header(label, GTK_WIDGET(view), G_CALLBACK(close_tab));
    g_signal_connect_object(view, "notify::title", G_CALLBACK(update_title), label, 0);
    g_signal_connect(view, "notify::uri", G_CALLBACK(sync_uri), NULL);
    g_signal_connect(view, "notify::uri", G_CALLBACK(sync_bg), NULL);
    g_signal_connect(view, "scroll-event", G_CALLBACK(scroll_zoom), NULL);
    g_signal_connect(view, "create", G_CALLBACK(popup), NULL);
    g_signal_connect(view, "close", G_CALLBACK(close_tab), NULL);
    int i = gtk_notebook_append_page(tabs, GTK_WIDGET(view), header);
    gtk_widget_show(GTK_WIDGET(view));
    show_panel(TRUE);
    gtk_notebook_set_current_page(tabs, i);
    update_title(view, NULL, GTK_LABEL(label));
    sync_uri(view, NULL, NULL);
}

static void navigate(WebKitWebView *view, const char *input) {
    g_autofree char *value = g_strdup(input);
    g_strstrip(value);
    if (!view || !*value) return;
    if (g_str_equal(value, "about:blank")) {
        set_bg(view, "#0d0d0c");
        webkit_web_view_load_html(view, NEW_TAB_HTML, "about:blank");
        return;
    }
    g_autofree char *url = NULL;
    if (g_ascii_strncasecmp(value, "https://", 8) && g_ascii_strncasecmp(value, "http://", 7)) {
        if (strstr(value, "://")) return;
        url = g_strconcat("https://", value, NULL);
    }
    set_bg(view, "#ffffff");
    webkit_web_view_load_uri(view, url ? url : value);
}

static void open_tab(const char *url) {
    WebKitWebView *view = WEBKIT_WEB_VIEW(webkit_web_view_new_with_context(browser));
    attach_tab(view, NULL);
    navigate(view, url);
    if (g_str_equal(url, "about:blank")) gtk_widget_grab_focus(GTK_WIDGET(address));
}

// Never hand a chat-related view (or its cookie store) to the notebook.
static GtkWidget *chat_link(WebKitWebView *source, WebKitNavigationAction *action, gpointer data) {
    const char *uri = webkit_uri_request_get_uri(webkit_navigation_action_get_request(action));
    if (uri && webkit_navigation_action_is_user_gesture(action) &&
        (g_str_has_prefix(uri, "https://") || g_str_has_prefix(uri, "http://"))) open_tab(uri);
    return NULL;
}

// Allow notifications only for the operator's Diablet chat origin (never browser tabs).
static void init_chat_notifications(WebKitWebContext *ctx, gpointer data) {
    WebKitSecurityOrigin *origin = webkit_security_origin_new_for_uri((const char *)data);
    if (!origin) return;
    GList *allowed = g_list_prepend(NULL, origin);
    webkit_web_context_initialize_notification_permissions(ctx, allowed, NULL);
    g_list_free_full(allowed, (GDestroyNotify)webkit_security_origin_unref);
}

static gboolean chat_permission(WebKitWebView *view, WebKitPermissionRequest *req, gpointer data) {
    if (WEBKIT_IS_NOTIFICATION_PERMISSION_REQUEST(req)) {
        webkit_permission_request_allow(req);
        return TRUE;
    }
    // Microphone dictation: allow audio only. Video capture (camera) is always denied.
    if (WEBKIT_IS_USER_MEDIA_PERMISSION_REQUEST(req)) {
        WebKitUserMediaPermissionRequest *media = WEBKIT_USER_MEDIA_PERMISSION_REQUEST(req);
        if (webkit_user_media_permission_is_for_audio_device(media) &&
            !webkit_user_media_permission_is_for_video_device(media)) {
            webkit_permission_request_allow(req);
        } else {
            webkit_permission_request_deny(req);
        }
        return TRUE;
    }
    return FALSE;
}

static void send_desktop_notify(const char *title, const char *body) {
    GDBusConnection *bus = g_bus_get_sync(G_BUS_TYPE_SESSION, NULL, NULL);
    if (!bus) return;
    GVariantBuilder actions, hints;
    g_variant_builder_init(&actions, G_VARIANT_TYPE("as"));
    g_variant_builder_init(&hints, G_VARIANT_TYPE("a{sv}"));
    g_dbus_connection_call(bus, "org.freedesktop.Notifications", "/org/freedesktop/Notifications",
        "org.freedesktop.Notifications", "Notify",
        g_variant_new("(susssasa{sv}i)", "Diablet", (guint32)0, "dialog-information",
            title && *title ? title : "Diablet", body ? body : "", &actions, &hints, (gint32)-1),
        NULL, G_DBUS_CALL_FLAGS_NONE, -1, NULL, NULL, NULL);
    g_object_unref(bus);
}

static gboolean chat_notify(WebKitWebView *view, WebKitNotification *notif, gpointer data) {
    send_desktop_notify(webkit_notification_get_title(notif), webkit_notification_get_body(notif));
    return TRUE;
}

// Mirror Diablet's "(N) Diablet" title into the window and header bar.
static void chat_title_changed(WebKitWebView *view, GParamSpec *prop, gpointer data) {
    const char *title = webkit_web_view_get_title(view);
    if (!title || !*title) return;
    if (main_win) gtk_window_set_title(main_win, title);
    if (main_header) gtk_header_bar_set_title(main_header, title);
}

static void enter_url(GtkEntry *entry, gpointer data) {
    navigate(active(), gtk_entry_get_text(entry));
}

// Each immutable vector is [name, url, NULL]. They come only from the local
// config file through Go, and are freed together with the array.
void desktop_bookmark(char **bm) {
    if (!bookmarks) bookmarks = g_ptr_array_new_with_free_func((GDestroyNotify)g_strfreev);
    g_ptr_array_add(bookmarks, g_strdupv(bm));
}

void desktop_clear_bookmarks(void) {
    if (bookmarks) g_ptr_array_set_size(bookmarks, 0);
}

static void show_bookmark_rows(void);
static void destroy_child(GtkWidget *child, gpointer data);

static void open_bookmark(GtkButton *button, gpointer data) {
    guint index = GPOINTER_TO_UINT(data);
    if (!bookmarks || index >= bookmarks->len) return;
    g_autofree char *url = g_strdup(((char **)g_ptr_array_index(bookmarks, index))[1]);
    if (active()) navigate(active(), url);
    gtk_widget_hide(bookmark_popover);
}

// Middle click opens in a new tab directly (GtkButton does not emit "clicked"
// for button 2); left click keeps GTK's normal "clicked".
static gboolean middle_bookmark(GtkWidget *button, GdkEventButton *event, gpointer data) {
    if (event->button != 2) return FALSE;
    guint index = GPOINTER_TO_UINT(data);
    if (!bookmarks || index >= bookmarks->len) return TRUE;
    g_autofree char *url = g_strdup(((char **)g_ptr_array_index(bookmarks, index))[1]);
    open_tab(url);
    gtk_widget_hide(bookmark_popover);
    return TRUE;
}

static void remove_bookmark(GtkButton *button, gpointer data) {
    removeBookmark(bookmark_handle, GPOINTER_TO_UINT(data));
}

static GtkWidget *dim_label(const char *text) {
    GtkWidget *label = gtk_label_new(text);
    gtk_label_set_xalign(GTK_LABEL(label), 0);
    gtk_style_context_add_class(gtk_widget_get_style_context(label), GTK_STYLE_CLASS_DIM_LABEL);
    return label;
}

static void show_bookmark_rows(void) {
    gtk_container_foreach(GTK_CONTAINER(bookmark_list), destroy_child, NULL);
    if (!bookmarks || !bookmarks->len) {
        gtk_container_add(GTK_CONTAINER(bookmark_list), dim_label("No bookmarks yet"));
    }
    for (guint i = 0; bookmarks && i < bookmarks->len; i++) {
        char **bm = g_ptr_array_index(bookmarks, i);
        GtkBox *row = GTK_BOX(gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 4));
        gtk_container_set_border_width(GTK_CONTAINER(row), 2);
        GtkWidget *open = gtk_button_new_with_label(bm[0]);
        gtk_widget_set_tooltip_text(open, bm[1]);
        gtk_widget_set_hexpand(open, TRUE);
        gtk_button_set_relief(GTK_BUTTON(open), GTK_RELIEF_NONE);
        gtk_button_set_always_show_image(GTK_BUTTON(open), TRUE);
        GtkWidget *name = gtk_bin_get_child(GTK_BIN(open));
        if (GTK_IS_LABEL(name)) {
            gtk_label_set_xalign(GTK_LABEL(name), 0);
            gtk_label_set_ellipsize(GTK_LABEL(name), PANGO_ELLIPSIZE_END);
            gtk_label_set_width_chars(GTK_LABEL(name), 22);
            gtk_label_set_max_width_chars(GTK_LABEL(name), 32);
        }
        g_signal_connect(open, "clicked", G_CALLBACK(open_bookmark), GUINT_TO_POINTER(i));
        g_signal_connect(open, "button-press-event", G_CALLBACK(middle_bookmark), GUINT_TO_POINTER(i));
        gtk_box_pack_start(row, open, TRUE, TRUE, 0);
        GtkWidget *remove = gtk_button_new_with_label("×");
        gtk_button_set_relief(GTK_BUTTON(remove), GTK_RELIEF_NONE);
        gtk_widget_set_tooltip_text(remove, "Remove bookmark");
        gtk_widget_set_focus_on_click(remove, FALSE);
        g_signal_connect(remove, "clicked", G_CALLBACK(remove_bookmark), GUINT_TO_POINTER(i));
        gtk_box_pack_end(row, remove, FALSE, FALSE, 0);
        gtk_container_add(GTK_CONTAINER(bookmark_list), GTK_WIDGET(row));
    }
    gtk_widget_show_all(bookmark_list);
}

// Called by Go after every bookmark change. Keeps the popover open on row
// deletion so the user sees the updated list immediately.
void desktop_show_bookmarks(void) {
    if (!bookmark_list) return;
    show_bookmark_rows();
    update_star();
}

static void toggle_bookmark(GtkButton *button, gpointer data) {
    WebKitWebView *view = active();
    const char *uri = view ? webkit_web_view_get_uri(view) : NULL;
    if (!web_uri(uri)) return;
    const char *title = webkit_web_view_get_title(view);
    toggleBookmark(bookmark_handle, (char *)uri, (char *)(title && *title ? title : ""));
}

static void new_tab(GtkButton *button, gpointer data) { open_tab("about:blank"); }
static void back(GtkButton *button, gpointer data) { if (active()) webkit_web_view_go_back(active()); }
static void forward(GtkButton *button, gpointer data) { if (active()) webkit_web_view_go_forward(active()); }
static void reload(GtkButton *button, gpointer data) { if (active()) webkit_web_view_reload(active()); }

// Each immutable string vector is [name, display text, argv..., NULL]. Only local
// buttons and Ctrl+J can open a terminal; reads never create or focus one.
void desktop_preset(char **preset) {
    if (!presets) presets = g_ptr_array_new_with_free_func((GDestroyNotify)g_strfreev);
    g_ptr_array_add(presets, g_strdupv(preset));
}

static VteTerminal *active_terminal(void) {
    int i = gtk_notebook_get_current_page(term_tabs);
    if (i < 0) return NULL;
    GtkWidget *page = gtk_notebook_get_nth_page(term_tabs, i);
    return VTE_TERMINAL(gtk_bin_get_child(GTK_BIN(page)));
}

static void hide_terminal(void) {
    if (!gtk_widget_get_visible(term_panel)) return;
    term_height = gtk_widget_get_allocated_height(GTK_WIDGET(vertical)) - gtk_paned_get_position(vertical);
    gtk_widget_hide(term_panel);
    set_class(term_btn, "panel-on", FALSE);
    gtk_widget_grab_focus(gtk_paned_get_child1(paned));
}

static void close_terminal(VteTerminal *term, gpointer data) {
    GtkWidget *page = gtk_widget_get_parent(GTK_WIDGET(term));
    if (!page) return;
    int i = gtk_notebook_page_num(term_tabs, page);
    if (i < 0) return;
    gboolean current = i == gtk_notebook_get_current_page(term_tabs);
    gtk_widget_destroy(page);
    VteTerminal *next = active_terminal();
    if (!next) hide_terminal();
    else if (current && gtk_widget_get_visible(term_panel)) gtk_widget_grab_focus(GTK_WIDGET(next));
}

static void child_exited(VteTerminal *term, gint status, gpointer data) {
    close_terminal(term, NULL);
}

static void spawned(VteTerminal *term, GPid pid, GError *error, gpointer data) {
    if (!term || !error) return; // closed during spawn, or success
    GtkWindow *win = GTK_WINDOW(gtk_widget_get_toplevel(GTK_WIDGET(term)));
    GtkWidget *dialog = gtk_message_dialog_new(win, GTK_DIALOG_DESTROY_WITH_PARENT,
        GTK_MESSAGE_ERROR, GTK_BUTTONS_CLOSE, "Could not start terminal: %s", error->message);
    g_signal_connect(dialog, "response", G_CALLBACK(gtk_widget_destroy), NULL);
    gtk_widget_show(dialog);
    close_terminal(term, NULL);
}

static void open_terminal(GtkButton *button, gpointer data) {
    char **preset = data;
    VteTerminal *term = VTE_TERMINAL(vte_terminal_new());
    GdkRGBA fg, bg;
    gdk_rgba_parse(&fg, "#faf7f2");
    gdk_rgba_parse(&bg, "#111110");
    vte_terminal_set_colors(term, &fg, &bg, NULL, 0);
    vte_terminal_set_scrollback_lines(term, 10000);
    g_object_set_data_full(G_OBJECT(term), "preset-name", g_strdup(preset[0]), g_free);
    GtkWidget *page = gtk_scrolled_window_new(NULL, NULL);
    gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(page), GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
    gtk_container_add(GTK_CONTAINER(page), GTK_WIDGET(term));
    GtkWidget *header = tab_header(gtk_label_new(preset[0]), GTK_WIDGET(term), G_CALLBACK(close_terminal));
    GtkWidget *dot = gtk_label_new("●");
    set_class(dot, "term-dot", TRUE);
    gtk_box_pack_start(GTK_BOX(header), dot, FALSE, FALSE, 0);
    gtk_box_reorder_child(GTK_BOX(header), dot, 0);
    gtk_widget_show(dot);
    g_signal_connect(term, "child-exited", G_CALLBACK(child_exited), NULL);
    int i = gtk_notebook_append_page(term_tabs, page, header);
    gtk_widget_show_all(page);
    gtk_notebook_set_current_page(term_tabs, i);
    gtk_widget_grab_focus(GTK_WIDGET(term));

    const char *shell = g_getenv("SHELL");
    char *local[] = {(char *)(shell && *shell ? shell : "/bin/bash"), NULL};
    g_auto(GStrv) env = g_environ_unsetenv(g_get_environ(), "DIABLET_AUTH_TOKEN");
    env = g_environ_unsetenv(env, "TERM"); // let VTE advertise its own terminal type
    vte_terminal_spawn_async(term, VTE_PTY_DEFAULT, g_get_home_dir(), preset[2] ? preset + 2 : local,
        env, G_SPAWN_SEARCH_PATH | VTE_SPAWN_NO_PARENT_ENVV, NULL, NULL, NULL, -1, NULL, spawned, NULL);
}

static void toggle_terminal(GtkButton *button, gpointer data) {
    if (gtk_widget_get_visible(term_panel)) {
        hide_terminal();
        return;
    }
    gtk_widget_show(term_panel);
    set_class(term_btn, "panel-on", TRUE);
    int height = gtk_widget_get_allocated_height(GTK_WIDGET(vertical));
    gtk_paned_set_position(vertical, MAX(0, height - term_height));
    VteTerminal *term = active_terminal();
    if (term) gtk_widget_grab_focus(GTK_WIDGET(term));
    else open_terminal(NULL, g_ptr_array_index(presets, 0));
}

static void destroy_child(GtkWidget *child, gpointer data) {
    gtk_widget_destroy(child);
}

void desktop_clear_presets(void) {
    // Disconnect launch buttons before freeing the vectors they reference.
    gtk_container_foreach(GTK_CONTAINER(preset_buttons), destroy_child, NULL);
    g_ptr_array_set_size(presets, 0);
}

static void show_preset_buttons(void) {
    for (guint i = 0; i < presets->len; i++) {
        char **preset = g_ptr_array_index(presets, i);
        g_autofree char *name = g_strconcat("+ ", preset[0], NULL);
        GtkWidget *b = gtk_button_new_with_label(name);
        set_class(b, "preset-chip", TRUE);
        gtk_widget_set_focus_on_click(b, FALSE);
        gtk_box_pack_start(preset_buttons, b, FALSE, FALSE, 0);
        g_signal_connect(b, "clicked", G_CALLBACK(open_terminal), preset);
    }
    gtk_widget_show_all(GTK_WIDGET(preset_buttons));
}

typedef struct {
    uintptr_t editor;
    GtkWidget *list, *name, *command, *error;
} PresetDialog;

static void show_preset_rows(PresetDialog *ui);

static void change_preset(GtkButton *button, gpointer data) {
    PresetDialog *ui = data;
    GtkWidget *row = gtk_widget_get_ancestor(GTK_WIDGET(button), GTK_TYPE_LIST_BOX_ROW);
    int remove = row ? gtk_list_box_row_get_index(GTK_LIST_BOX_ROW(row)) : -1;
    char *error = savePresets(ui->editor, remove,
        (char *)gtk_entry_get_text(GTK_ENTRY(ui->name)), (char *)gtk_entry_get_text(GTK_ENTRY(ui->command)));
    gtk_label_set_text(GTK_LABEL(ui->error), error ? error : "");
    if (error) {
        free(error);
        return;
    }
    if (!row) {
        gtk_entry_set_text(GTK_ENTRY(ui->name), "");
        gtk_entry_set_text(GTK_ENTRY(ui->command), "");
        gtk_widget_grab_focus(ui->name);
    }
    show_preset_buttons();
    show_preset_rows(ui);
}

static GtkWidget *preset_label(const char *text, int width) {
    GtkWidget *label = gtk_label_new(text);
    gtk_label_set_xalign(GTK_LABEL(label), 0);
    gtk_label_set_ellipsize(GTK_LABEL(label), PANGO_ELLIPSIZE_END);
    gtk_label_set_width_chars(GTK_LABEL(label), width);
    gtk_widget_set_tooltip_text(label, text);
    return label;
}

static void show_preset_rows(PresetDialog *ui) {
    gtk_container_foreach(GTK_CONTAINER(ui->list), destroy_child, NULL);
    for (guint i = 0; i < presets->len; i++) {
        char **preset = g_ptr_array_index(presets, i);
        GtkBox *row = GTK_BOX(gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 8));
        gtk_box_pack_start(row, preset_label(preset[0], 18), FALSE, FALSE, 4);
        GtkWidget *cmd = preset_label(preset[2] ? preset[1] : "(default shell)", 32);
        gtk_style_context_add_class(gtk_widget_get_style_context(cmd), GTK_STYLE_CLASS_DIM_LABEL);
        gtk_box_pack_start(row, cmd, TRUE, TRUE, 0);
        GtkWidget *remove = gtk_button_new_with_label("×");
        gtk_button_set_relief(GTK_BUTTON(remove), GTK_RELIEF_NONE);
        gtk_widget_set_tooltip_text(remove, "Remove preset");
        gtk_box_pack_end(row, remove, FALSE, FALSE, 0);
        g_signal_connect(remove, "clicked", G_CALLBACK(change_preset), ui);
        gtk_container_add(GTK_CONTAINER(ui->list), GTK_WIDGET(row));
    }
    gtk_widget_show_all(ui->list);
}

static void manage_presets(GtkButton *button, gpointer data) {
    GtkWindow *win = GTK_WINDOW(gtk_widget_get_toplevel(GTK_WIDGET(button)));
    GtkWidget *dialog = gtk_dialog_new_with_buttons("Terminal presets", win,
        GTK_DIALOG_MODAL | GTK_DIALOG_DESTROY_WITH_PARENT, "Close", GTK_RESPONSE_CLOSE, NULL);
    g_signal_connect(dialog, "response", G_CALLBACK(gtk_widget_destroy), NULL);
    PresetDialog *ui = g_new0(PresetDialog, 1);
    g_object_set_data_full(G_OBJECT(dialog), "preset-dialog", ui, g_free);
    ui->editor = (uintptr_t)data;
    GtkBox *box = GTK_BOX(gtk_dialog_get_content_area(GTK_DIALOG(dialog)));
    gtk_container_set_border_width(GTK_CONTAINER(box), 16);
    gtk_box_set_spacing(box, 10);
    GtkWidget *scroll = gtk_scrolled_window_new(NULL, NULL);
    gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(scroll), GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
    gtk_scrolled_window_set_min_content_height(GTK_SCROLLED_WINDOW(scroll), 160);
    gtk_scrolled_window_set_shadow_type(GTK_SCROLLED_WINDOW(scroll), GTK_SHADOW_IN);
    gtk_box_pack_start(box, scroll, TRUE, TRUE, 0);
    ui->list = gtk_list_box_new();
    gtk_list_box_set_selection_mode(GTK_LIST_BOX(ui->list), GTK_SELECTION_NONE);
    gtk_container_add(GTK_CONTAINER(scroll), ui->list);
    show_preset_rows(ui);

    GtkGrid *form = GTK_GRID(gtk_grid_new());
    gtk_grid_set_column_spacing(form, 8);
    gtk_grid_set_row_spacing(form, 4);
    gtk_box_pack_start(box, GTK_WIDGET(form), FALSE, FALSE, 0);
    ui->name = gtk_entry_new();
    ui->command = gtk_entry_new();
    gtk_entry_set_placeholder_text(GTK_ENTRY(ui->name), "e.g. Server SSH");
    gtk_entry_set_placeholder_text(GTK_ENTRY(ui->command), "empty = default shell, e.g. ssh user@host");
    gtk_entry_set_width_chars(GTK_ENTRY(ui->command), 40);
    gtk_widget_set_hexpand(ui->command, TRUE);
    GtkWidget *name = gtk_label_new("Name"), *command = gtk_label_new("Command");
    gtk_widget_set_halign(name, GTK_ALIGN_START);
    gtk_widget_set_halign(command, GTK_ALIGN_START);
    gtk_grid_attach(form, name, 0, 0, 1, 1);
    gtk_grid_attach(form, command, 1, 0, 1, 1);
    gtk_grid_attach(form, ui->name, 0, 1, 1, 1);
    gtk_grid_attach(form, ui->command, 1, 1, 1, 1);
    GtkWidget *add = gtk_button_new_with_label("Add");
    gtk_grid_attach(form, add, 2, 1, 1, 1);
    g_signal_connect(add, "clicked", G_CALLBACK(change_preset), ui);
    g_signal_connect_swapped(ui->command, "activate", G_CALLBACK(gtk_button_clicked), add);
    ui->error = gtk_label_new(NULL);
    gtk_label_set_xalign(GTK_LABEL(ui->error), 0);
    gtk_label_set_line_wrap(GTK_LABEL(ui->error), TRUE);
    gtk_style_context_add_class(gtk_widget_get_style_context(ui->error), GTK_STYLE_CLASS_ERROR);
    gtk_box_pack_start(box, ui->error, FALSE, FALSE, 0);
    gtk_widget_grab_focus(ui->name);
    gtk_widget_show_all(dialog);
}

static void terminal_panel(uintptr_t editor) {
    term_panel = gtk_box_new(GTK_ORIENTATION_VERTICAL, 0);
    gtk_paned_pack2(vertical, term_panel, FALSE, FALSE);
    GtkBox *bar = GTK_BOX(gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 5));
    set_class(GTK_WIDGET(bar), "diablet-term-bar", TRUE);
    gtk_box_pack_start(GTK_BOX(term_panel), GTK_WIDGET(bar), FALSE, FALSE, 0);
    GtkWidget *scroll = gtk_scrolled_window_new(NULL, NULL);
    gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(scroll), GTK_POLICY_AUTOMATIC, GTK_POLICY_NEVER);
    gtk_box_pack_start(bar, scroll, TRUE, TRUE, 0);
    preset_buttons = GTK_BOX(gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 5));
    gtk_container_add(GTK_CONTAINER(scroll), GTK_WIDGET(preset_buttons));
    show_preset_buttons();
    GtkWidget *manage = gtk_button_new_with_label("⚙");
    gtk_button_set_relief(GTK_BUTTON(manage), GTK_RELIEF_NONE);
    gtk_widget_set_tooltip_text(manage, "Manage terminal presets");
    gtk_box_pack_end(bar, manage, FALSE, FALSE, 0);
    g_signal_connect(manage, "clicked", G_CALLBACK(manage_presets), (gpointer)editor);
    term_tabs = GTK_NOTEBOOK(gtk_notebook_new());
    set_class(GTK_WIDGET(term_tabs), "diablet-term-tabs", TRUE);
    gtk_notebook_set_scrollable(term_tabs, TRUE);
    gtk_box_pack_start(GTK_BOX(term_panel), GTK_WIDGET(term_tabs), TRUE, TRUE, 0);
    gtk_widget_show_all(GTK_WIDGET(bar));
    gtk_widget_show(GTK_WIDGET(term_tabs));
    gtk_widget_set_no_show_all(term_panel, TRUE);
}

// Called synchronously by desktopIdle on the GTK thread. The title is
// borrowed until control returns to GTK; the caller owns the plain text.
int desktop_terminal(char **title, char **text) {
    if (!gtk_toggle_button_get_active(share_term)) return FALSE;
    VteTerminal *term = active_terminal();
    if (!term) return TRUE;
#if VTE_CHECK_VERSION(0, 78, 0)
    const char *name = vte_terminal_get_termprop_string(term, VTE_TERMPROP_XTERM_TITLE, NULL);
#else
    const char *name = vte_terminal_get_window_title(term);
#endif
    *title = (char *)(name && *name ? name : g_object_get_data(G_OBJECT(term), "preset-name"));
    glong row;
    vte_terminal_get_cursor_position(term, NULL, &row);
    glong first = MAX(0, row - vte_terminal_get_row_count(term) - 500);
    *text = vte_terminal_get_text_range_format(term, VTE_FORMAT_TEXT, first, 0,
        row, vte_terminal_get_column_count(term), NULL);
    if (*text) g_strchomp(*text);
    return TRUE;
}

static gboolean terminal_key(VteTerminal *term, GdkEventKey *event) {
    // Shift+0 and Shift++ produce different symbols across keyboard layouts.
    guint k = gdk_keyval_to_lower(event->keyval), base;
    GdkKeymap *map = gdk_keymap_get_for_display(gtk_widget_get_display(GTK_WIDGET(term)));
    if (gdk_keymap_translate_keyboard_state(map, event->hardware_keycode,
            event->state & ~GDK_SHIFT_MASK, event->group, &base, NULL, NULL, NULL) &&
            (base == GDK_KEY_0 || base == GDK_KEY_plus || base == GDK_KEY_minus)) k = base;
    double zoom = vte_terminal_get_font_scale(term);
    switch (k) {
    case GDK_KEY_c: vte_terminal_copy_clipboard_format(term, VTE_FORMAT_TEXT); return TRUE;
    case GDK_KEY_v: vte_terminal_paste_clipboard(term); return TRUE;
    case GDK_KEY_w: close_terminal(term, NULL); return TRUE;
    case GDK_KEY_equal: case GDK_KEY_plus: case GDK_KEY_KP_Add: zoom += 0.1; break;
    case GDK_KEY_underscore: case GDK_KEY_minus: case GDK_KEY_KP_Subtract: zoom -= 0.1; break;
    case GDK_KEY_parenright: case GDK_KEY_0: case GDK_KEY_KP_0: zoom = 1; break;
    default: return FALSE;
    }
    vte_terminal_set_font_scale(term, CLAMP(zoom, 0.3, 5.0));
    return TRUE;
}

#define PASTE_MAX_BYTES (10 * 1024 * 1024)

// Clipboard images arrive as a borrowed pixbuf: encode it as PNG in memory,
// hand base64 to the chat's default script world and release every buffer.
// pixbuf is owned by GTK (transfer none) — never unref it here.
static void paste_chat_image(GtkClipboard *clip, GdkPixbuf *pixbuf, gpointer data) {
    if (!pixbuf || !chat_view) return;
    gsize len = 0;
    gchar *png = NULL;
    GError *error = NULL;
    if (!gdk_pixbuf_save_to_buffer(pixbuf, &png, &len, "png", &error, NULL)) {
        if (error) g_error_free(error);
        return;
    }
    if (!png || len == 0 || len > PASTE_MAX_BYTES) { g_free(png); return; }
    g_autofree gchar *b64 = g_base64_encode((const guchar *)png, len);
    g_free(png);
    if (!b64) return;
    g_autoptr(GDateTime) now = g_date_time_new_now_local();
    g_autofree char *stamp = g_date_time_format(now, "%Y%m%d-%H%M%S");
    g_autofree char *script = g_strdup_printf(
        "(()=>{const el=document.getElementById('composerWrap');if(!el)return;"
        "const bin=atob('%s');const bytes=new Uint8Array(bin.length);"
        "for(let i=0;i<bin.length;i++)bytes[i]=bin.charCodeAt(i);"
        "const file=new File([bytes],'screenshot-%s.png',{type:'image/png'});"
        "const dt=new DataTransfer();dt.items.add(file);"
        "el.dispatchEvent(new DragEvent('drop',{bubbles:true,cancelable:true,dataTransfer:dt}));})()",
        b64, stamp ? stamp : "pasted");
    webkit_web_view_evaluate_javascript(chat_view, script, -1, NULL, NULL, NULL, NULL, NULL);
}

static gboolean key(GtkWidget *win, GdkEventKey *event, gpointer data) {
    GtkWidget *focus = gtk_window_get_focus(GTK_WINDOW(win));
    GdkModifierType mods = event->state & gtk_accelerator_get_default_mod_mask();
    if (event->keyval == GDK_KEY_F12 && !VTE_IS_TERMINAL(focus) && gtk_widget_get_visible(panel)) {
        toggle_inspector(active());
        return TRUE;
    }
    if (!(event->state & GDK_CONTROL_MASK)) return FALSE;
    guint k = gdk_keyval_to_lower(event->keyval);
    if (mods == GDK_CONTROL_MASK && k == GDK_KEY_b) { toggle_panel(NULL, NULL); return TRUE; }
    if (mods == GDK_CONTROL_MASK && k == GDK_KEY_j) { toggle_terminal(NULL, NULL); return TRUE; }
    if (VTE_IS_TERMINAL(focus)) {
        return mods == (GDK_CONTROL_MASK | GDK_SHIFT_MASK) && terminal_key(VTE_TERMINAL(focus), event);
    }
    if (mods == (GDK_CONTROL_MASK | GDK_SHIFT_MASK) && k == GDK_KEY_i && gtk_widget_get_visible(panel)) {
        toggle_inspector(active());
        return TRUE;
    }
    if (k == GDK_KEY_t) { new_tab(NULL, NULL); return TRUE; }
    if (mods == GDK_CONTROL_MASK && k == GDK_KEY_v && chat_view && focus == GTK_WIDGET(chat_view)) {
        // Only an image is handled here; text keeps the native WebKit paste.
        GtkClipboard *clip = gtk_clipboard_get(GDK_SELECTION_CLIPBOARD);
        if (gtk_clipboard_wait_is_text_available(clip)) return FALSE;
        if (gtk_clipboard_wait_is_image_available(clip)) {
            gtk_clipboard_request_image(clip, paste_chat_image, NULL);
            return TRUE;
        }
    }
    WebKitWebView *view = active();
    if (!view || !gtk_widget_get_visible(panel)) return FALSE;
    double zoom = webkit_web_view_get_zoom_level(view);
    switch (k) {
    case GDK_KEY_w: close_tab(view, NULL); return TRUE;
    case GDK_KEY_equal: case GDK_KEY_plus: case GDK_KEY_KP_Add: zoom += 0.1; break;
    case GDK_KEY_minus: case GDK_KEY_KP_Subtract: zoom -= 0.1; break;
    case GDK_KEY_0: case GDK_KEY_KP_0: zoom = 1; break;
    default: return FALSE;
    }
    webkit_web_view_set_zoom_level(view, CLAMP(zoom, 0.3, 5.0));
    return TRUE;
}

static void toggle_share(GtkToggleButton *button, gpointer handle) {
    // Programmatic updates emit toggled synchronously. Publish only the
    // final coupled permissions, never a transient control-only grant.
    static gboolean updating;
    if (updating) return;
    updating = TRUE;
    if (button == control_tab && gtk_toggle_button_get_active(control_tab)) {
        gtk_toggle_button_set_active(share_tab, TRUE);
        show_panel(TRUE);
    } else if (!gtk_toggle_button_get_active(share_tab)) {
        set_control_off();
    }
    gboolean tab = gtk_toggle_button_get_active(share_tab);
    gboolean control = gtk_toggle_button_get_active(control_tab);
    gboolean term = gtk_toggle_button_get_active(share_term);
    gtk_button_set_label(GTK_BUTTON(share_tab), tab ? "Share tab: ON" : "Share tab: OFF");
    gtk_button_set_label(GTK_BUTTON(control_tab), control ? "Control tab: ON" : "Control tab: OFF");
    gtk_button_set_label(GTK_BUTTON(share_term), term ? "Share term: ON" : "Share term: OFF");
    set_class(GTK_WIDGET(share_tab), GTK_STYLE_CLASS_DESTRUCTIVE_ACTION, tab);
    set_class(GTK_WIDGET(share_term), GTK_STYLE_CLASS_DESTRUCTIVE_ACTION, term);
    set_class(GTK_WIDGET(control_tab), GTK_STYLE_CLASS_DESTRUCTIVE_ACTION, control);
    set_class(GTK_WIDGET(control_tab), "control-on", control);
    set_class(nav_bar, "control-on", control);
    desktopToggle((uintptr_t)handle, tab, control, term);
    updating = FALSE;
}

static GtkToggleButton *share_button(GtkHeaderBar *header, const char *label, uintptr_t toggle) {
    GtkWidget *b = gtk_toggle_button_new_with_label(label);
    gtk_widget_set_focus_on_click(b, FALSE);
    gtk_header_bar_pack_end(header, b);
    g_signal_connect(b, "toggled", G_CALLBACK(toggle_share), (gpointer)toggle);
    return GTK_TOGGLE_BUTTON(b);
}

static void win_active_changed(GtkWindow *win, GParamSpec *prop, gpointer data) {
    if (!chat_view) return;
    gboolean focused = gtk_window_is_active(win);
    webkit_web_view_evaluate_javascript(chat_view,
        focused
            ? "window.__diabletHidden=false;document.dispatchEvent(new Event('visibilitychange'));"
            : "window.__diabletHidden=true;document.dispatchEvent(new Event('visibilitychange'));",
        -1, NULL, NULL, NULL, NULL, NULL);
}

static void shutdown_ui(GtkWidget *win, gpointer data) {
    desktopToggle((uintptr_t)data, FALSE, FALSE, FALSE);
    gtk_main_quit();
}

static void nav_button(GtkBox *box, const char *label, GCallback cb) {
    GtkWidget *b = gtk_button_new_with_label(label);
    gtk_button_set_relief(GTK_BUTTON(b), GTK_RELIEF_NONE);
    gtk_widget_set_focus_on_click(b, FALSE);
    gtk_box_pack_start(box, b, FALSE, FALSE, 0);
    g_signal_connect(b, "clicked", cb, NULL);
}

static GtkWidget *header_button(GtkHeaderBar *header, const char *label, GCallback cb) {
    GtkWidget *b = gtk_button_new_with_label(label);
    gtk_widget_set_focus_on_click(b, FALSE);
    gtk_header_bar_pack_start(header, b);
    g_signal_connect(b, "clicked", cb, NULL);
    return b;
}

static void set_window_icon(GtkWidget *win, const void *data, size_t len) {
    GdkPixbufLoader *loader = gdk_pixbuf_loader_new_with_type("png", NULL);
    if (!loader) return;
    gboolean written = gdk_pixbuf_loader_write(loader, data, len, NULL);
    if (gdk_pixbuf_loader_close(loader, NULL) && written) {
        // Borrowed from loader; both GTK setters take their own reference.
        GdkPixbuf *pix = gdk_pixbuf_loader_get_pixbuf(loader);
        if (pix) {
            gtk_window_set_default_icon(pix);
            gtk_window_set_icon(GTK_WINDOW(win), pix);
        }
    }
    g_object_unref(loader);
}

void desktop_run(char *url, char *start, uintptr_t toggle, uintptr_t editor, uintptr_t bookmarks_editor,
                 const void *icon, size_t icon_len) {
    GtkWidget *win = gtk_window_new(GTK_WINDOW_TOPLEVEL);
    main_win = GTK_WINDOW(win);
    set_window_icon(win, icon, icon_len);
    gtk_window_set_title(main_win, "Diablet");
    gtk_window_set_default_size(main_win, 1440, 900);
    g_signal_connect(win, "destroy", G_CALLBACK(shutdown_ui), (gpointer)toggle);
    g_signal_connect(win, "key-press-event", G_CALLBACK(key), NULL);
    g_signal_connect(win, "notify::is-active", G_CALLBACK(win_active_changed), NULL);

    GtkHeaderBar *header = GTK_HEADER_BAR(gtk_header_bar_new());
    main_header = header;
    gtk_header_bar_set_show_close_button(header, TRUE);
    gtk_header_bar_set_title(header, "Diablet");
    gtk_window_set_titlebar(GTK_WINDOW(win), GTK_WIDGET(header));
    browser_btn = header_button(header, "Browser", G_CALLBACK(toggle_panel));
    term_btn = header_button(header, "Terminal", G_CALLBACK(toggle_terminal));
    share_term = share_button(header, "Share term: OFF", toggle);
    share_tab = share_button(header, "Share tab: OFF", toggle);
    control_tab = share_button(header, "Control tab: OFF", toggle);

    GtkBox *root = GTK_BOX(gtk_box_new(GTK_ORIENTATION_VERTICAL, 0));
    gtk_container_add(GTK_CONTAINER(win), GTK_WIDGET(root));

    vertical = GTK_PANED(gtk_paned_new(GTK_ORIENTATION_VERTICAL));
    gtk_box_pack_start(root, GTK_WIDGET(vertical), TRUE, TRUE, 0);
    paned = GTK_PANED(gtk_paned_new(GTK_ORIENTATION_HORIZONTAL));
    gtk_paned_pack1(vertical, GTK_WIDGET(paned), TRUE, TRUE);
    terminal_panel(editor);
    WebKitWebContext *chat = profile("chat");
    g_signal_connect_data(chat, "initialize-notification-permissions",
        G_CALLBACK(init_chat_notifications), g_strdup(url), (GClosureNotify)g_free, 0);
    browser = profile("browser");
    GtkWidget *left = webkit_web_view_new_with_context(chat);
    chat_view = WEBKIT_WEB_VIEW(left);
    webkit_settings_set_enable_fullscreen(webkit_web_view_get_settings(WEBKIT_WEB_VIEW(left)), FALSE);
    // Media stream (microphone dictation) only on the chat view, never on browser tabs.
    webkit_settings_set_enable_media_stream(webkit_web_view_get_settings(WEBKIT_WEB_VIEW(left)), TRUE);
    set_bg(WEBKIT_WEB_VIEW(left), "#191817");
    gtk_paned_pack1(paned, left, TRUE, TRUE);
    g_signal_connect(left, "create", G_CALLBACK(chat_link), NULL);
    g_signal_connect(left, "permission-request", G_CALLBACK(chat_permission), NULL);
    g_signal_connect(left, "show-notification", G_CALLBACK(chat_notify), NULL);
    g_signal_connect(left, "notify::title", G_CALLBACK(chat_title_changed), NULL);
    // Wayland/GTK3 does not flip document.hidden on minimize or unfocus; mirror
    // GtkWindow:is-active into document.hidden so background turn alerts fire.
    WebKitUserScript *vis = webkit_user_script_new(
        "try{window.__diabletHidden=false;"
        "Object.defineProperty(document,'hidden',{configurable:true,get:()=>!!window.__diabletHidden});"
        "Object.defineProperty(document,'visibilityState',{configurable:true,get:()=>window.__diabletHidden?'hidden':'visible'});"
        "}catch(_){}",
        WEBKIT_USER_CONTENT_INJECT_TOP_FRAME, WEBKIT_USER_SCRIPT_INJECT_AT_DOCUMENT_START, NULL, NULL);
    webkit_user_content_manager_add_script(webkit_web_view_get_user_content_manager(chat_view), vis);
    webkit_user_script_unref(vis);
    webkit_web_view_load_uri(WEBKIT_WEB_VIEW(left), url);

    panel = gtk_box_new(GTK_ORIENTATION_VERTICAL, 0);
    gtk_paned_pack2(paned, panel, TRUE, TRUE);
    gtk_paned_set_position(paned, split);
    GtkBox *nav = GTK_BOX(gtk_box_new(GTK_ORIENTATION_HORIZONTAL, 3));
    nav_bar = GTK_WIDGET(nav);
    set_class(nav_bar, "diablet-nav", TRUE);
    gtk_box_pack_start(GTK_BOX(panel), GTK_WIDGET(nav), FALSE, FALSE, 0);
    nav_button(nav, "←", G_CALLBACK(back));
    nav_button(nav, "→", G_CALLBACK(forward));
    nav_button(nav, "↻", G_CALLBACK(reload));
    address = GTK_ENTRY(gtk_entry_new());
    gtk_entry_set_placeholder_text(address, "https://");
    gtk_box_pack_start(nav, GTK_WIDGET(address), TRUE, TRUE, 0);
    g_signal_connect(address, "activate", G_CALLBACK(enter_url), NULL);
    bookmark_handle = bookmarks_editor;
    star = GTK_BUTTON(gtk_button_new_with_label("☆"));
    gtk_button_set_relief(star, GTK_RELIEF_NONE);
    gtk_widget_set_focus_on_click(GTK_WIDGET(star), FALSE);
    gtk_widget_set_sensitive(GTK_WIDGET(star), FALSE);
    gtk_widget_set_tooltip_text(GTK_WIDGET(star), "Bookmark this page");
    gtk_box_pack_start(nav, GTK_WIDGET(star), FALSE, FALSE, 0);
    g_signal_connect(star, "clicked", G_CALLBACK(toggle_bookmark), NULL);
    bookmark_list = gtk_list_box_new();
    gtk_list_box_set_selection_mode(GTK_LIST_BOX(bookmark_list), GTK_SELECTION_NONE);
    gtk_container_set_border_width(GTK_CONTAINER(bookmark_list), 6);
    GtkWidget *scroll = gtk_scrolled_window_new(NULL, NULL);
    gtk_scrolled_window_set_policy(GTK_SCROLLED_WINDOW(scroll), GTK_POLICY_NEVER, GTK_POLICY_AUTOMATIC);
    gtk_scrolled_window_set_min_content_width(GTK_SCROLLED_WINDOW(scroll), 260);
    gtk_widget_set_size_request(scroll, 260, -1);
    gtk_scrolled_window_set_min_content_height(GTK_SCROLLED_WINDOW(scroll), 48);
    gtk_scrolled_window_set_max_content_height(GTK_SCROLLED_WINDOW(scroll), 360);
    gtk_scrolled_window_set_propagate_natural_height(GTK_SCROLLED_WINDOW(scroll), TRUE);
    gtk_container_add(GTK_CONTAINER(scroll), bookmark_list);
    bookmark_popover = gtk_popover_new(NULL);
    gtk_container_add(GTK_CONTAINER(bookmark_popover), scroll);
    gtk_widget_show(scroll);
    GtkWidget *menu = gtk_menu_button_new();
    gtk_button_set_label(GTK_BUTTON(menu), "▾");
    gtk_button_set_relief(GTK_BUTTON(menu), GTK_RELIEF_NONE);
    gtk_widget_set_focus_on_click(menu, FALSE);
    gtk_widget_set_tooltip_text(menu, "Bookmarks");
    gtk_menu_button_set_popover(GTK_MENU_BUTTON(menu), bookmark_popover);
    gtk_box_pack_start(nav, menu, FALSE, FALSE, 0);
    show_bookmark_rows();
    tabs = GTK_NOTEBOOK(gtk_notebook_new());
    gtk_notebook_set_scrollable(tabs, TRUE);
    GtkWidget *add_tab = gtk_button_new_with_label("+");
    gtk_button_set_relief(GTK_BUTTON(add_tab), GTK_RELIEF_NONE);
    gtk_widget_set_focus_on_click(add_tab, FALSE);
    gtk_widget_set_tooltip_text(add_tab, "New tab (Ctrl+T)");
    g_signal_connect(add_tab, "clicked", G_CALLBACK(new_tab), NULL);
    gtk_widget_show(add_tab);
    gtk_notebook_set_action_widget(tabs, add_tab, GTK_PACK_END);
    gtk_box_pack_start(GTK_BOX(panel), GTK_WIDGET(tabs), TRUE, TRUE, 0);
    g_signal_connect(tabs, "switch-page", G_CALLBACK(switch_tab), NULL);
    g_signal_connect_after(tabs, "switch-page", G_CALLBACK(switched_tab), NULL);
    open_tab(start);
    set_class(browser_btn, "panel-on", TRUE);
    gtk_widget_show_all(win);
    gtk_main();
    g_clear_pointer(&presets, g_ptr_array_unref);
    g_clear_pointer(&bookmarks, g_ptr_array_unref);
    g_object_unref(chat);
    g_object_unref(browser);
}

static gboolean idle(gpointer job) {
    desktopIdle((uintptr_t)job);
    return G_SOURCE_REMOVE;
}

// Only entry from a background goroutine. No GTK/WebKit access here.
void desktop_queue(uintptr_t job) { g_idle_add(idle, (gpointer)job); }
void desktop_off(void) {
    set_control_off();
    gtk_toggle_button_set_active(share_tab, FALSE);
    gtk_toggle_button_set_active(share_term, FALSE);
}

static cairo_status_t write_png(void *data, const unsigned char *buf, unsigned int len) {
    GByteArray *png = data;
    if (len > 5 * 1024 * 1024 - png->len) return CAIRO_STATUS_WRITE_ERROR;
    g_byte_array_append(png, buf, len);
    return CAIRO_STATUS_SUCCESS;
}

static void image_ready(GObject *source, GAsyncResult *result, gpointer job) {
    WebKitWebView *view = WEBKIT_WEB_VIEW(source);
    cairo_surface_t *surface = webkit_web_view_get_snapshot_finish(view, result, NULL);
    desktopImage((uintptr_t)job, (char *)webkit_web_view_get_uri(view),
        (char *)webkit_web_view_get_title(view), surface);
}

// Worker thread: consume the standalone snapshot, without touching WebKit.
void *desktop_png(void *surface, int *length) {
    if (!surface) return NULL;
    GByteArray *png = g_byte_array_new();
    cairo_status_t status = cairo_surface_write_to_png_stream(surface, write_png, png);
    cairo_surface_destroy(surface);
    if (status != CAIRO_STATUS_SUCCESS) {
        g_byte_array_unref(png);
        return NULL;
    }
    *length = png->len;
    return g_byte_array_free(png, FALSE);
}

// The notebook is the only source of views for the bridge. Check the
// switches again on the GTK thread immediately before dispatch.
static WebKitWebView *shared_view(gboolean control) {
    if (!gtk_toggle_button_get_active(share_tab)) return NULL;
    if (control && (!gtk_toggle_button_get_active(control_tab) || !gtk_widget_get_visible(panel))) return NULL;
    return active();
}

typedef struct {
    uintptr_t job;
    WebKitWebView *view;
} Navigation;

static gboolean navigation_ready(gpointer data) {
    Navigation *nav = data;
    WebKitWebView *view = nav->view;
    if (view == shared_view(TRUE)) {
        desktopLocation(nav->job, (char *)webkit_web_view_get_uri(view), (char *)webkit_web_view_get_title(view));
    } else {
        desktopText(nav->job, NULL);
    }
    g_object_unref(view);
    g_free(nav);
    return G_SOURCE_REMOVE;
}

static void settle_location(uintptr_t job, WebKitWebView *view) {
    Navigation *nav = g_new(Navigation, 1);
    *nav = (Navigation){job, g_object_ref(view)};
    g_timeout_add(50, navigation_ready, nav);
}

static void action_ready(GObject *source, GAsyncResult *result, gpointer job) {
    g_autoptr(GError) error = NULL;
    g_autoptr(JSCValue) value = webkit_web_view_call_async_javascript_function_finish(
        WEBKIT_WEB_VIEW(source), result, &error);
    g_autofree char *json = value && jsc_value_is_string(value) ? jsc_value_to_string(value) : NULL;
    // A navigating click settles in the outgoing document's pagehide.
    // Read the destination natively after WebKit has committed the load.
    if (json && g_str_equal(json, "{\"navigating\":true}")) {
        settle_location((uintptr_t)job, WEBKIT_WEB_VIEW(source));
    } else {
        desktopText((uintptr_t)job, json);
    }
}

// TRUE transfers the job to exactly one callback. The caller owns all
// strings, and retains the cancellable until dispatch has returned.
int desktop_read(uintptr_t job, GCancellable *cancel, const char *want, const char *url,
                 const char *dom_engine_js, const char *json) {
    gboolean screenshot = g_str_equal(want, "screenshot");
    gboolean control = !screenshot && !g_str_equal(want, "text") && !g_str_equal(want, "snapshot");
    WebKitWebView *view = shared_view(control);
    if (!view || g_cancellable_is_cancelled(cancel)) return FALSE;
    if (screenshot) {
        webkit_web_view_get_snapshot(view, WEBKIT_SNAPSHOT_REGION_VISIBLE, WEBKIT_SNAPSHOT_OPTIONS_NONE,
            cancel, image_ready, (gpointer)job);
    } else if (g_str_equal(want, "goto") || g_str_equal(want, "back") || g_str_equal(want, "reload")) {
        // Both Go endpoints validated the scheme, host, length and control characters.
        if (g_str_equal(want, "goto")) navigate(view, url);
        else if (g_str_equal(want, "back")) webkit_web_view_go_back(view);
        else webkit_web_view_reload(view);
        settle_location(job, view);
    } else {
        GVariantDict dict;
        g_variant_dict_init(&dict, NULL);
        g_variant_dict_insert(&dict, "req", "s", json);
        g_autoptr(GVariant) args = g_variant_ref_sink(g_variant_dict_end(&dict));
        webkit_web_view_call_async_javascript_function(view, dom_engine_js, -1, args,
            "diablet-read", NULL, cancel, action_ready, (gpointer)job);
    }
    return TRUE;
}
