// Body of WebKit's async function in the isolated diablet-read world.
// `req` is a string argument, never part of the source.
return (async function run(reqJSON) {
    'use strict';
    const {want, interactive, selector, ref, value = '', key, direction, amount = 600,
           timeout_ms = 5000} = JSON.parse(reqJSON);
    const delay = ms => new Promise(resolve => setTimeout(resolve, ms));
    const reply = (text, error_code, error) => JSON.stringify({
        url: location.href, title: document.title, text, error_code, error
    });
    const fail = (code, message) => reply('', code, message);
    const refuse = () => fail('not_interactable', 'element is not interactable');
    if (want === 'text') return reply(document.body?.innerText || '');

    const roles = new Set(['button', 'link', 'textbox', 'searchbox', 'checkbox', 'radio', 'switch',
        'combobox', 'listbox', 'option', 'tab', 'menuitem', 'slider']);
    const clean = s => (s || '').replace(/\s+/g, ' ').trim();
    const short = s => s.length > 240 ? s.slice(0, 239).replace(/[\uD800-\uDBFF]$/, '') + '…' : s;
    const parent = el => el.parentElement || el.getRootNode().host;
    const hidden = (el, style = getComputedStyle(el)) =>
        el.matches('script,style,noscript,template,[aria-hidden="true" i]') ||
        style.display === 'none' || style.visibility === 'hidden' || style.visibility === 'collapse';
    function box(el) {
        const rect = el.getBoundingClientRect();
        return rect.width > 0 && rect.height > 0;
    }
    function visible(el) {
        if (!el || !box(el)) return false;
        for (let p = el; p; p = parent(p)) if (hidden(p)) return false;
        return true;
    }

    // Don't fold hidden instructions, script source or form values into a name.
    function labelText(el) {
        if (!el || hidden(el)) return '';
        let text = '';
        for (const child of el.childNodes) {
            if (child.nodeType === Node.TEXT_NODE) text += child.data;
            if (child.nodeType === Node.ELEMENT_NODE) text += ' ' + labelText(child) + ' ';
            if (text.length > 512) break;
        }
        return clean(text);
    }
    function name(el) {
        const ids = el.getAttribute('aria-labelledby');
        const by = ids && ids.split(/\s+/).map(id => labelText(el.getRootNode().getElementById(id))).join(' ');
        const labels = el.labels && Array.from(el.labels, labelText).join(' ');
        return short(clean(by) || clean(el.getAttribute('aria-label')) || clean(labels) ||
            labelText(el.closest('label')) || clean(el.getAttribute('placeholder')) ||
            clean(el.getAttribute('title')) || clean(el.getAttribute('alt')) || labelText(el));
    }
    function role(el) {
        const explicit = el.getAttribute('role');
        if (roles.has(explicit)) return explicit;
        if (el.matches('a[href]')) return 'link';
        if (el.matches('input')) {
            if (['button', 'submit', 'reset', 'image'].includes(el.type)) return 'button';
            return ({text:'textbox', search:'searchbox', range:'slider'})[el.type] || el.type;
        }
        if (el.matches('textarea,[contenteditable="true" i]')) return 'textbox';
        if (el.matches('select')) return el.multiple ? 'listbox' : 'combobox';
        if (el.matches('summary,button')) return el.localName;
        return 'button';
    }
    const nativeToggle = el => el.matches('input[type=checkbox],input[type=radio]');
    const ariaToggle = el => el.matches('[role=checkbox],[role=radio],[role=switch]');
    const checked = el => nativeToggle(el) ? String(el.checked) : el.getAttribute('aria-checked');
    const disabled = el => el.matches(':disabled') || !!el.closest('[aria-disabled=true],[inert]');
    function summary(el, id) {
        const parts = [role(el), JSON.stringify(name(el))];
        if (id) parts.push(`[ref=${id}]`);
        if (checked(el) !== null) parts.push('checked=' + checked(el));
        if (disabled(el)) parts.push('disabled');
        if (el.matches(':required,[aria-required=true]')) parts.push('required');
        if (el.matches('[aria-expanded]')) parts.push('expanded=' + el.getAttribute('aria-expanded'));
        if (el.matches('[aria-selected=true],option:checked')) parts.push('selected');
        if (el.matches('[aria-invalid=true]')) parts.push('invalid');
        if (el.matches('input,textarea,select')) {
            const current = el.type === 'password' ? '[REDACTED]' : el.type === 'file' ? '' : el.value;
            parts.push('value=' + JSON.stringify(short(current)));
            if (el.matches('select')) parts.push('selected=' + JSON.stringify(short(el.selectedOptions[0]?.text || '')));
        } else if (el.isContentEditable) parts.push('value=' + JSON.stringify(short(el.innerText)));
        return parts.join(' ');
    }

    function snapshot() {
        if (!Object.hasOwn(window, '__diabletSnap')) {
            window.__diabletSnap = {gen: 0, url: '', map: new Map()};
            // A document restored from the back/forward cache keeps its world.
            addEventListener('pagehide', () => window.__diabletSnap.map.clear());
        }
        const snap = window.__diabletSnap;
        snap.gen++;
        snap.url = location.href;
        snap.map.clear();
        const root = selector ? document.querySelector(selector) : document.body;
        if (!root) return fail('not_found', 'snapshot root not found');
        for (let p = parent(root); p; p = parent(p)) if (hidden(p)) return reply('');
        const lines = [], encoder = new TextEncoder();
        let remaining = 128 * 1024; // desktop.MaxText, including newlines
        function emit(line) {
            if (!line) return;
            const size = line.length >= remaining ? remaining + 1 : encoder.encode(line).length + 1;
            if (size > remaining) {
                if (remaining > 4) {
                    const buf = new Uint8Array(remaining - 4);
                    const {read} = encoder.encodeInto(line, buf);
                    lines.push(line.slice(0, read) + '…');
                }
                remaining = 0;
                return;
            }
            remaining -= size;
            lines.push(line);
        }
        function walk(el, suppressText, pointer) {
            const style = getComputedStyle(el);
            if (hidden(el, style)) return;
            const rendered = box(el);
            const cursor = style.cursor === 'pointer';
            const control = rendered && (el.matches('a[href],button,input,textarea,select,summary,[contenteditable="true" i]') ||
                roles.has(el.getAttribute('role')) || el.tabIndex >= 0 || el.hasAttribute('onclick') ||
                (cursor && !pointer && !el.matches('label')));
            if (rendered && el.matches('h1,h2,h3,h4,h5,h6,[role=alert],[role=status]')) {
                emit((el.getAttribute('role') || el.localName) + ' ' + labelText(el));
                suppressText = true;
            }
            if (remaining && control && snap.map.size < 1500) {
                const id = 'e' + (snap.map.size + 1);
                emit(summary(el, id));
                snap.map.set(id, el);
                suppressText = true;
            }
            // A display:contents or zero-size wrapper can have visible children.
            const children = el.localName === 'slot' ? el.assignedNodes({flatten:true}) :
                el.shadowRoot?.childNodes || el.childNodes;
            for (const child of children) {
                if (!remaining) break;
                if (child.nodeType === Node.ELEMENT_NODE) walk(child, suppressText, cursor);
                else if (child.nodeType === Node.TEXT_NODE && !interactive && !suppressText && rendered)
                    emit(clean(child.data));
            }
        }
        walk(root, false, false);
        return reply(lines.join('\n'));
    }

    function keys(el, code) {
        const send = type => el.dispatchEvent(new KeyboardEvent(type, {
            key: code === 'Space' ? ' ' : code, code, bubbles: true, cancelable: true, composed: true
        }));
        let ok = send('keydown');
        if (ok && (code === 'Enter' || code === 'Space')) ok = send('keypress');
        return send('keyup') && ok;
    }
    function click(el) {
        const before = checked(el);
        for (const type of ['pointerdown', 'mousedown', 'pointerup', 'mouseup']) {
            const EventType = type.startsWith('pointer') ? PointerEvent : MouseEvent;
            el.dispatchEvent(new EventType(type, {bubbles:true, cancelable:true, composed:true,
                view: window, pointerType:'mouse', buttons:type.endsWith('down') ? 1 : 0}));
        }
        if (!el.isConnected || disabled(el) || el.matches('input[type=file]')) return false;
        if (el.click) el.click();
        else el.dispatchEvent(new MouseEvent('click', {bubbles:true, cancelable:true, composed:true}));
        if (!nativeToggle(el) && ariaToggle(el) && el.isConnected && checked(el) === before) {
            const label = el.closest('label');
            if (label && label !== el) label.click();
            else keys(el, 'Space');
        }
        return true;
    }
    function change(el, prototype, property, next) {
        if (prototype) Object.getOwnPropertyDescriptor(prototype, property).set.call(el, next);
        else el.textContent = next;
        el.dispatchEvent(new InputEvent('input', {bubbles:true, composed:true, inputType:'insertText'}));
        el.dispatchEvent(new Event('change', {bubbles:true}));
    }
    function scroll() {
        let scroller = document.scrollingElement || document.documentElement;
        if (scroller.scrollHeight <= scroller.clientHeight) {
            for (let p = document.activeElement; p; p = parent(p)) {
                if (p.scrollHeight > p.clientHeight && /auto|scroll/.test(getComputedStyle(p).overflowY)) {
                    scroller = p;
                    break;
                }
            }
        }
        const top = direction === 'top' ? 0 : direction === 'bottom' ? scroller.scrollHeight :
            scroller.scrollTop + (direction === 'up' ? -amount : amount);
        scroller.scrollTo({top, behavior:'instant'});
        return scroller;
    }
    async function wait() {
        const until = performance.now() + timeout_ms;
        for (;;) {
            if (!selector && !value ? document.readyState === 'complete' :
                (!selector || Array.from(document.querySelectorAll(selector)).some(visible)) &&
                (!value || document.body?.innerText.includes(value))) return true;
            const left = until - performance.now();
            if (left <= 0) return false;
            await delay(Math.min(left, 100));
        }
    }

    try {
        if (want === 'snapshot') return snapshot();
        let el, scroller, desired;
        if (ref) {
            const snap = window.__diabletSnap;
            el = snap?.url === location.href && snap.map instanceof Map && snap.map.get(ref);
            if (!el?.isConnected || el.ownerDocument !== document)
                return fail('stale_ref', 'element ref is stale; run desktop-tab snapshot again');
            if (want === 'fill' && el.matches('input[type=password]'))
                return fail('password_refused', 'cannot fill password fields');
            if (!visible(el) || disabled(el) || el.matches('input[type=file]') ||
                el.closest('label')?.control?.type === 'file') return refuse();
            el.scrollIntoView({block:'center', inline:'nearest'});
            el.focus?.({preventScroll:true});
        }
        switch (want) {
        case 'click':
            if (!click(el)) return refuse();
            break;
        case 'fill':
            if (el.readOnly || el.matches('[aria-readonly=true]')) return refuse();
            if (el.matches('input')) {
                if (el.type === 'password') return fail('password_refused', 'cannot fill password fields');
                if (el.type === 'file') return refuse();
                change(el, HTMLInputElement.prototype, 'value', value);
            } else if (el.matches('textarea')) change(el, HTMLTextAreaElement.prototype, 'value', value);
            else if (el.matches('[contenteditable="true" i]')) change(el, null, null, value);
            else return refuse();
            break;
        case 'select': {
            if (!el.matches('select')) return refuse();
            const options = Array.from(el.options);
            const option = options.find(o => o.value === value) || options.find(o => o.text.trim() === value.trim()) ||
                options.find(o => o.text.trim().toLowerCase() === value.trim().toLowerCase());
            if (!option) return fail('not_found', 'option not found');
            if (disabled(option)) return refuse();
            change(el, HTMLSelectElement.prototype, 'selectedIndex', option.index);
            break;
        }
        case 'check': case 'uncheck':
            if (!nativeToggle(el) && !ariaToggle(el)) return refuse();
            desired = String(want === 'check');
            if (checked(el) !== desired) {
                if (el.matches('input[type=radio]') && want === 'uncheck')
                    change(el, HTMLInputElement.prototype, 'checked', false);
                else if (!click(el)) return refuse();
            }
            break;
        case 'press': {
            el = document.activeElement || document.body;
            while (el?.shadowRoot?.activeElement) el = el.shadowRoot.activeElement;
            if (!el || disabled(el) || el.matches('input[type=file]')) return refuse();
            const before = checked(el);
            if (keys(el, key) && el.isConnected && checked(el) === before) {
                const button = el.matches('button,[role=button],input[type=button],input[type=submit],input[type=reset]');
                if ((key === 'Enter' && (button || el.matches('a[href],[role=link]'))) ||
                    (key === 'Space' && (button || nativeToggle(el) || ariaToggle(el)))) el.click();
                else if (key === 'Enter' && el.form && !el.matches('textarea'))
                    HTMLFormElement.prototype.requestSubmit.call(el.form);
            }
            break;
        }
        case 'scroll': scroller = scroll(); break;
        case 'wait':
            if (!await wait()) return fail('timeout', 'wait timed out');
            break;
        default: return refuse();
        }
        // No delayed mutations: settle only to read back the effects.
        // A navigating click may freeze the old document and its timers.
        const leaving = await new Promise(resolve => {
            function done(event) {
                removeEventListener('pagehide', done);
                clearTimeout(timer);
                resolve(!!event);
            }
            const timer = setTimeout(done, 50);
            addEventListener('pagehide', done);
        });
        // WebKit can now report the new location, not the outgoing document's.
        if (leaving) return JSON.stringify({navigating:true});
        if (desired && checked(el) !== desired) return refuse();
        const lines = [scroller ? `scrollY: ${scroller.scrollTop} / ${scroller.scrollHeight - scroller.clientHeight}` :
            el && el !== document.body ? summary(el, ref) : 'OK'];
        for (const alert of document.querySelectorAll('[role=alert]')) {
            if (visible(alert)) lines.push('alert ' + labelText(alert));
        }
        return reply(lines.join('\n'));
    } catch (e) {
        if (selector && e.name === 'SyntaxError') return fail('invalid_selector', 'invalid CSS selector');
        return refuse();
    }
})(req);
