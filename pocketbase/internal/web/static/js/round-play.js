// Alpine.js component for the live round play page.
//
// Ported from static/js/round-play.js with one change: requests go through
// window.gt.api, which attaches the bearer token, instead of through a fetch
// that read Django's CSRF meta tag. The endpoints, the payloads and the
// hole-syncing behaviour are unchanged — they are the same routes the Django
// page called.
//
// Offline support: a shot that cannot reach the server — because the browser
// reports no network, or because the request itself fails in a weak-signal
// area where the browser still claims to be online — is stored in localStorage
// under a per-round key and shown straight away as "pending". Changing hole
// works the same way. Once anything is pending, later shots queue behind it
// too, so the server receives them in the order they were played. undoShot
// removes the last pending shot on the hole. Queued operations are replayed in
// order by the shared drain in golftrack.js — which runs on every page, so the
// queue is not stranded if the golfer leaves this page — and this page reloads
// to show the server state once its own queue is empty.
function roundPlay(initData) {
  return {
    round: initData,
    holes: initData.holes,
    currentHole: initData.currentHole,
    loading: false,
    error: null,
    editingShot: null,
    editClub: '',

    // Offline state
    offline: !window.gt.isOnline(),
    syncing: false,
    queueKey: window.gt.offlineQueue.prefix + initData.id,
    queue: [],

    // --- Alpine lifecycle ---

    init() {
      var self = this;
      window.addEventListener('gt-connectivity', function (e) {
        self.offline = !e.detail.online;
        if (!self.offline) self.syncQueue();
      });
      window.addEventListener('gt-queue-drained', function (e) {
        if (e.detail.roundId === self.round.id) self.syncQueue();
      });
      window.addEventListener('gt-sync-rejected', function (e) {
        // Shown now but left in storage: the reload after syncing consumes it
        // in init(), so the message survives that reload.
        if (e.detail.roundId === self.round.id) self.showRejected([e.detail.op]);
      });
      this.loadQueue();
      this.showRejected(window.gt.offlineQueue.takeRejected(this.round.id));
      if (!this.offline && this.queue.length > 0) {
        this.syncQueue();
      }
    },

    // --- Offline queue ---

    loadQueue() {
      this.queue = window.gt.offlineQueue.read(this.queueKey);
      for (var i = 0; i < this.queue.length; i++) {
        var op = this.queue[i];
        if (op.op === 'addShot') this._applyPendingShot(op);
        if (op.op === 'setHole') this.currentHole = op.holeNumber;
      }
    },

    saveQueue() {
      window.gt.offlineQueue.write(this.queueKey, this.queue);
    },

    _newOp(fields) {
      return Object.assign({
        // For a shot this is also its server id (see newShotId), so the same
        // shot replayed after a lost reply is recognised, not duplicated.
        tempId: window.gt.newShotId(),
        userId: window.gt.userId(),
      }, fields);
    },

    _enqueue(op) {
      // Re-read first: the shared drain may have sent (and removed) operations
      // since this page last looked, and writing the stale copy back would
      // send them a second time.
      var current = window.gt.offlineQueue.read(this.queueKey);
      if (op.op === 'setHole') {
        // Only the last hole change matters; the shot routes address a hole by
        // number, so dropping earlier ones cannot reorder any shot.
        current = current.filter(function (q) { return q.op !== 'setHole'; });
      }
      this.queue = current.concat([op]);
      this.saveQueue();
    },

    _applyPendingShot(op) {
      var hole = this.holes.find(function (h) { return h.holeNumber === op.holeNumber; });
      if (!hole) return;
      if (hole.shots.find(function (s) { return s.id === op.tempId; })) return;
      hole.shots = hole.shots.concat([{
        id: op.tempId,
        club: op.club,
        shotNumber: hole.shots.length + 1,
        pending: true,
      }]);
      hole.strokes = hole.shots.length;
      this.holes = this.holes.slice();
    },

    // _shouldQueue: offline, or something is already waiting — a write sent
    // straight to the server now would land ahead of the shots queued before it.
    _shouldQueue() {
      return this.offline || window.gt.offlineQueue.read(this.queueKey).length > 0;
    },

    showRejected(list) {
      if (!list || list.length === 0) return;
      var parts = list.map(function (op) {
        if (op.op === 'addShot') return op.club + ' on hole ' + op.holeNumber + ' (' + op.message + ')';
        return 'move to hole ' + op.holeNumber + ' (' + op.message + ')';
      });
      this.error = 'Not saved after reconnecting: ' + parts.join('; ');
    },

    // syncQueue defers the actual replay to the shared drain in golftrack.js,
    // which also runs on pages that have no Alpine component; this page only
    // needs to know when its own round is fully synced so it can reload.
    async syncQueue() {
      if (this.syncing || this.queue.length === 0) return;
      this.syncing = true;
      try {
        await window.gt.offlineQueue.drain();
        this.queue = window.gt.offlineQueue.read(this.queueKey);
        if (this.queue.length === 0) {
          // All offline writes synced — reload to get authoritative server
          // state, keeping any refusal message for the reloaded page.
          window.location.reload();
        }
      } finally {
        this.syncing = false;
      }
    },

    // --- Computed ---

    get hole() {
      return this.holes.find(h => h.holeNumber === this.currentHole) || null;
    },

    get holeNumbers() {
      return this.holes.map(h => h.holeNumber).sort((a, b) => a - b);
    },

    get canGoPrev() {
      return this.currentHole > this.holeNumbers[0];
    },

    get canGoNext() {
      return this.currentHole < this.holeNumbers[this.holeNumbers.length - 1];
    },

    get totalStrokes() {
      return this.holes.reduce((s, h) => s + h.strokes, 0);
    },

    get hasPendingOnCurrentHole() {
      var hole = this.currentHole;
      return this.queue.some(function (q) {
        return q.op === 'addShot' && q.holeNumber === hole;
      });
    },

    // --- Navigation ---

    async prevHole() {
      const idx = this.holeNumbers.indexOf(this.currentHole);
      if (idx > 0) await this.navigateTo(this.holeNumbers[idx - 1]);
    },

    async nextHole() {
      const idx = this.holeNumbers.indexOf(this.currentHole);
      if (idx < this.holeNumbers.length - 1) await this.navigateTo(this.holeNumbers[idx + 1]);
    },

    async navigateTo(holeNumber) {
      if (this.loading) return;
      this.editingShot = null;
      this.error = null;
      if (this._shouldQueue()) {
        this._queueHole(holeNumber);
        return;
      }
      this.loading = true;
      try {
        const data = await window.gt.api(
          `/api/rounds/${this.round.id}/current-hole`,
          { method: 'PATCH', body: JSON.stringify({ currentHole: holeNumber }) }
        );
        this.currentHole = data.currentHole;
        window.gt.refreshCachedPage();
      } catch (e) {
        if (e.network) {
          this._queueHole(holeNumber);
        } else {
          this.error = e.message;
        }
      } finally {
        this.loading = false;
      }
    },

    // Offline: move locally and remember to tell the server, so the reload
    // after syncing does not send the golfer back to an earlier hole.
    _queueHole(holeNumber) {
      this.currentHole = holeNumber;
      this._enqueue(this._newOp({ op: 'setHole', holeNumber: holeNumber }));
    },

    // --- Shot management ---

    async addShot(club) {
      if (this.loading) return;
      this.error = null;

      if (this._shouldQueue()) {
        this._queueShot(club);
        if (!this.offline) this.syncQueue();
        return;
      }

      this.loading = true;
      const id = window.gt.newShotId();
      try {
        const data = await window.gt.api(
          `/api/rounds/${this.round.id}/holes/${this.currentHole}/shots`,
          { method: 'POST', body: JSON.stringify({ club, id }) }
        );
        this.syncHole(data);
        window.gt.refreshCachedPage();
      } catch (e) {
        if (e.network) {
          // No signal, even though the browser says it is online: keep the
          // shot rather than lose it. It keeps the id it was sent with, so if
          // the server did save it the replay is recognised, not duplicated.
          this._queueShot(club, id);
        } else {
          this.error = e.message;
        }
      } finally {
        this.loading = false;
      }
    },

    _queueShot(club, id) {
      var fields = { op: 'addShot', holeNumber: this.currentHole, club: club };
      if (id) fields.tempId = id;
      var op = this._newOp(fields);
      this._enqueue(op);
      this._applyPendingShot(op);
    },

    async undoShot() {
      if (this.loading) return;
      this.error = null;

      // The last shot on a hole with anything pending is a pending one (they
      // were all taken after the last shot the server has), so undo it locally
      // whether or not the signal is back.
      if (this.hasPendingOnCurrentHole || this.offline) {
        var holeNumber = this.currentHole;
        this.queue = window.gt.offlineQueue.read(this.queueKey);
        var reversed = this.queue.slice().reverse();
        var lastPending = null;
        for (var i = 0; i < reversed.length; i++) {
          if (reversed[i].op === 'addShot' && reversed[i].holeNumber === holeNumber) {
            lastPending = reversed[i];
            break;
          }
        }
        if (!lastPending) {
          this.error = 'Go online to undo shots that were saved before you went offline';
          return;
        }
        var tempId = lastPending.tempId;
        this.queue = this.queue.filter(function (q) { return q !== lastPending; });
        this.saveQueue();
        var hole = this.holes.find(function (h) { return h.holeNumber === holeNumber; });
        if (hole) {
          hole.shots = hole.shots.filter(function (s) { return s.id !== tempId; });
          hole.strokes = hole.shots.length;
          this.holes = this.holes.slice();
        }
        return;
      }

      this.loading = true;
      try {
        const data = await window.gt.api(
          `/api/rounds/${this.round.id}/holes/${this.currentHole}/undo`,
          { method: 'POST', body: '{}' }
        );
        this.syncHole(data);
        window.gt.refreshCachedPage();
      } catch (e) {
        this.error = e.network ? 'No connection — try again when you have signal' : e.message;
      } finally {
        this.loading = false;
      }
    },

    startEdit(shot) {
      this.editingShot = shot.id;
      this.editClub = shot.club;
    },

    cancelEdit() {
      this.editingShot = null;
      this.editClub = '';
    },

    async saveEdit(shotId) {
      if (this.loading) return;
      this.loading = true;
      this.error = null;
      try {
        const updated = await window.gt.api(
          `/api/rounds/${this.round.id}/holes/${this.currentHole}/shots/${shotId}`,
          { method: 'PATCH', body: JSON.stringify({ club: this.editClub }) }
        );
        const hole = this.holes.find(h => h.holeNumber === this.currentHole);
        if (hole) {
          const idx = hole.shots.findIndex(s => s.id === shotId);
          if (idx >= 0) hole.shots[idx] = updated;
        }
        this.editingShot = null;
        this.editClub = '';
        window.gt.refreshCachedPage();
      } catch (e) {
        this.error = e.network ? 'No connection — try again when you have signal' : e.message;
      } finally {
        this.loading = false;
      }
    },

    async deleteShot(shotId) {
      if (this.loading) return;
      this.loading = true;
      this.error = null;
      try {
        const data = await window.gt.api(
          `/api/rounds/${this.round.id}/holes/${this.currentHole}/shots/${shotId}`,
          { method: 'DELETE' }
        );
        this.syncHole(data);
        this.editingShot = null;
        window.gt.refreshCachedPage();
      } catch (e) {
        this.error = e.network ? 'No connection — try again when you have signal' : e.message;
      } finally {
        this.loading = false;
      }
    },

    // --- Helpers ---

    syncHole(holeData) {
      const idx = this.holes.findIndex(h => h.holeNumber === holeData.holeNumber);
      if (idx >= 0) {
        this.holes[idx] = holeData;
        this.holes = [...this.holes]; // trigger Alpine reactivity
      }
    },
  };
}
