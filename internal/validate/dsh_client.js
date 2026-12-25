window.__ModuleLoader__.load({
  id: 'formal-gates-dsh',
  factory: require => ({
    name: 'formal-gates-dsh',
    inject: ['connection', 'uiConversation', 'slots'],
    apply(ctx) {
      const kind = 'formal-gates-confirmation';
      const endpoint = 'formal-gates/confirmation-display';
      const {createElement, useEffect, useRef, useState} = require('react');

      ctx.uiConversation.events.register({
        kind,
        target: 'chat',
        match(event) {
          if (event.type !== 'plugin:formal-gates/confirmation' || event.ignorable !== true) return null;
          const {receipt} = event.data;
          return {id: receipt, role: 'start'};
        },
        start: (_context, {event}) => event.data,
        update: ({state}) => state,
        buildViewNode({key, id, start, state}) {
          if (!start || !state) return null;
          return {
            key, kind, id, target: 'chat', anchorSeq: start.event.seq,
            location: start.location, visibility: 'visible', groupTree: 'turn', data: state,
          };
        },
      });

      function ConfirmationBody({node, session}) {
        const element = useRef(null);
        const [failure, setFailure] = useState('');
        const {body, receipt} = node.data;
        useEffect(() => {
          const text = element.current;
          if (!text) return;
          let intersecting = false;
          let sent = false;
          let mounted = true;
          const observeDisplay = () => {
            if (!intersecting || sent || document.visibilityState !== 'visible') return;
            requestAnimationFrame(() => requestAnimationFrame(() => {
              if (!mounted || !intersecting || sent || document.visibilityState !== 'visible' || text.textContent !== body) return;
              sent = true;
              observer.disconnect();
              ctx.connection.rpc.call('/api', endpoint, {session, receipt}).then(result => {
                if (!result.ok) throw new Error(result.error.message);
              }).catch(error => { if (mounted) setFailure(error.message); });
            }));
          };
          const observer = new IntersectionObserver(([entry]) => {
            intersecting = entry.isIntersecting;
            observeDisplay();
          });
          observer.observe(text);
          document.addEventListener('visibilitychange', observeDisplay);
          return () => {
            mounted = false;
            observer.disconnect();
            document.removeEventListener('visibilitychange', observeDisplay);
          };
        }, [body, receipt, session]);
        if (node.data.session !== session) return null;
        return createElement('section', null,
          createElement('div', {ref: element, style: {whiteSpace: 'pre-wrap', overflowWrap: 'anywhere'}}, body),
          failure ? createElement('div', {role: 'alert'}, failure) : null);
      }

      ctx.slots.inject('conversation.chat.node', () => ctx.slots.register({
        name: 'conversation.chat.node',
        key: kind,
        inject: session => ({session}),
      }, ConfirmationBody));
    },
  }),
});
