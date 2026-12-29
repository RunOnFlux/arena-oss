#nullable enable
using System;
using System.Collections.Generic;
using System.Runtime.ExceptionServices;
using System.Threading;

namespace FluxArena
{
    /// <summary>
    /// Calls the game where it asked to be called: on the SynchronizationContext current when this was made, which in Unity is the
    /// main thread's, else on the thread at hand. One call at a time and in order, whatever the context does. The game's own
    /// exception is the context's to report (Unity logs it), and stops no call after it.
    /// </summary>
    internal sealed class Caller
    {
        private readonly SynchronizationContext? context = SynchronizationContext.Current;
        private readonly Queue<Action> calls = new Queue<Action>();
        private bool running;

        public void Call(Action f)
        {
            lock (calls)
            {
                calls.Enqueue(f);
                if (running) return;
                running = true;
            }
            Go();
        }

        private void Go()
        {
            if (context != null)
            {
                context.Post(_ => Run(), null);
                return;
            }
            try
            {
                Run();
            }
            catch (Exception e)
            {
                // Not to whoever happened to bring the news, such as the connection's reader.
                var error = ExceptionDispatchInfo.Capture(e);
                ThreadPool.QueueUserWorkItem(_ => error.Throw());
            }
        }

        private void Run()
        {
            for (;;)
            {
                Action f;
                lock (calls)
                {
                    if (calls.Count == 0)
                    {
                        running = false;
                        return;
                    }
                    f = calls.Dequeue();
                }
                var done = false;
                try
                {
                    f();
                    done = true;
                }
                finally
                {
                    if (!done) Go();
                }
            }
        }
    }
}
