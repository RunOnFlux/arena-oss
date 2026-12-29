#nullable enable
using System;
using System.Threading;
using System.Threading.Tasks;
using UnityEngine;

namespace FluxArena
{
    /// <summary>
    /// Keeps a player's device ID and session in Unity's PlayerPrefs, for AuthConfig.Storage. Make it on the main thread, in Awake or
    /// later: it goes back there for each call, wherever it is called from.
    /// PlayerPrefs are not encrypted, as a browser's localStorage is not: who can read this user's files can play as this guest.
    /// </summary>
    public sealed class PlayerPrefsStorage : IStorage
    {
        private readonly SynchronizationContext main;
        private readonly int mainThread;

        public PlayerPrefsStorage()
        {
            main = SynchronizationContext.Current ?? throw new InvalidOperationException("make PlayerPrefsStorage on Unity's main thread, in Awake or later");
            mainThread = Thread.CurrentThread.ManagedThreadId;
        }

        public Task<string?> Get(string key) => OnMain(() => PlayerPrefs.HasKey(key) ? PlayerPrefs.GetString(key) : null);

        public Task Set(string key, string value) => OnMain<bool>(() =>
        {
            PlayerPrefs.SetString(key, value);
            PlayerPrefs.Save(); // at once: a refresh token works only once, so an old one read after a crash signs the player out
            return true;
        });

        public Task Remove(string key) => OnMain<bool>(() =>
        {
            PlayerPrefs.DeleteKey(key);
            PlayerPrefs.Save();
            return true;
        });

        private Task<T> OnMain<T>(Func<T> f)
        {
            var done = new TaskCompletionSource<T>(TaskCreationOptions.RunContinuationsAsynchronously);
            void Run()
            {
                try
                {
                    done.SetResult(f());
                }
                catch (Exception e)
                {
                    done.SetException(e);
                }
            }
            if (Thread.CurrentThread.ManagedThreadId == mainThread) Run();
            else main.Post(_ => Run(), null);
            return done.Task;
        }
    }
}
