package local

import (
	"bytes"
	"encoding/json"
)

// The event bridge is the entire push channel (DESIGN.md §11.3). Wails runtime
// events come out of the Go process, the bridge turns them into DOM
// CustomEvents, and `hx-trigger="local:notes-changed from:body"` does the rest.
// No WebSocket, no SSE, no long-poll: a server-push channel already exists, and
// adding a socket would mean a listening port, an origin story, a reconnect
// state machine, and a second lifecycle for zero capability gain.
//
// Two behaviours in here are subtle and load-bearing.
//
// Workspace scoping: a background workspace ingesting five thousand operations
// must never thrash the visible UI, so an event for a workspace other than the
// active one is dropped before it reaches the DOM.
//
// Echo suppression: a handler that swapped a card has already shown committed
// state, and letting the resulting change event also fire would make the
// enclosing list re-GET immediately — a redundant round-trip and a visible
// flicker. But the Wails event and the HTTP response travel different channels
// with no ordering guarantee, so keying suppression on "I made this request"
// is racy. Instead each framework response states its verdict in X-Allons-Echo,
// and an event that arrives first is *held* until the response resolves it.
// An unresolved event defaults to dispatch after 250ms, because a redundant
// refresh costs a round-trip while a wrongly suppressed one leaves the user
// looking at data that silently did not update.
func bridgeJS(topics []string, activeWorkspace string) []byte {
	topicsJSON, err := json.Marshal(topics)
	if err != nil {
		topicsJSON = []byte("[]")
	}
	activeJSON, err := json.Marshal(activeWorkspace)
	if err != nil {
		activeJSON = []byte(`""`)
	}

	var b bytes.Buffer
	b.WriteString("window.__allonsTopics = ")
	b.Write(topicsJSON)
	b.WriteString(";\nwindow.__allonsActiveWorkspace = ")
	b.Write(activeJSON)
	b.WriteString(";\n")
	b.WriteString(bridgeSource)
	return b.Bytes()
}

const bridgeSource = `(function () {
  'use strict';

  var TOPICS = window.__allonsTopics || [];
  var active = window.__allonsActiveWorkspace || '';

  var verdict = new Map(); // request id -> "suppress" | "dispatch"
  var held    = new Map(); // request id -> [[topic, detail], ...]

  function fire(topic, detail) {
    document.body.dispatchEvent(
      new CustomEvent(topic, { detail: detail, bubbles: true })
    );
  }

  function release(id) {
    var pending = held.get(id) || [];
    held.delete(id);
    if (verdict.get(id) === 'suppress') return;
    for (var i = 0; i < pending.length; i++) fire(pending[i][0], pending[i][1]);
  }

  document.body.addEventListener('htmx:afterRequest', function (e) {
    var xhr = e.detail && e.detail.xhr;
    if (!xhr) return;
    var id = xhr.getResponseHeader('X-Allons-Request');
    if (!id) return;
    verdict.set(id, xhr.getResponseHeader('X-Allons-Echo') || 'dispatch');
    release(id);
    setTimeout(function () { verdict.delete(id); held.delete(id); }, 10000);
  });

  function subscribe(topic) {
    window.runtime.EventsOn(topic, function (detail) {
      detail = detail || {};
      if (detail.workspace && detail.workspace !== active) return;

      var id = detail.origin && detail.origin.request;
      if (id && !verdict.has(id)) {
        if (!held.has(id)) held.set(id, []);
        held.get(id).push([topic, detail]);
        setTimeout(function () { release(id); }, 250);
        return;
      }
      if (id && verdict.get(id) === 'suppress') return;
      fire(topic, detail);
    });
  }

  if (window.runtime && window.runtime.EventsOn) {
    for (var i = 0; i < TOPICS.length; i++) subscribe(TOPICS[i]);
    window.runtime.EventsOn('local:workspace-changed', function (d) {
      if (d && d.workspace) active = d.workspace;
    });
  }

  window.allons = {
    refresh: function (sel, url) {
      return htmx.ajax('GET', url, { target: sel, swap: 'outerHTML' });
    },
    status: function () {
      return fetch('/_allons/status').then(function (r) { return r.json(); });
    },
    activeWorkspace: function () { return active; }
  };
})();
`
