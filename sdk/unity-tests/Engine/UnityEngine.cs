// The UnityEngine types the package and its sample use, with the signatures of Unity 6.3's scripting reference
// (docs.unity.com/en-us/engine/6000.3/script-reference). They let the Unity layer be compiled and its logic run here. They are
// no proof that it works in Unity, and are not part of the package.
using System;
using System.Collections.Generic;
using System.Threading;

namespace UnityEngine
{
    public class MonoBehaviour
    {
        private readonly CancellationTokenSource destroyed = new CancellationTokenSource();

        public CancellationToken destroyCancellationToken => destroyed.Token;

        /// <summary>The stand-in's own: ends the token as Unity does when it destroys the object.</summary>
        public void StubDestroy() => destroyed.Cancel();
    }

    /// <summary>In memory, and strict: only the thread that used it first may.</summary>
    public static class PlayerPrefs
    {
        private static readonly Dictionary<string, string> Kept = new Dictionary<string, string>();
        private static int thread;

        /// <summary>The stand-in's own: empties it, for the thread that is the main one from now on.</summary>
        public static void StubReset()
        {
            Kept.Clear();
            thread = Thread.CurrentThread.ManagedThreadId;
        }

        private static Dictionary<string, string> Here =>
            Thread.CurrentThread.ManagedThreadId == thread ? Kept : throw new InvalidOperationException("PlayerPrefs was called outside the main thread");

        public static bool HasKey(string key) => Here.ContainsKey(key);
        public static string GetString(string key) => Here.TryGetValue(key, out var v) ? v : "";
        public static void SetString(string key, string value) => Here[key] = value;
        public static void DeleteKey(string key) => Here.Remove(key);
        public static void Save() => _ = Here;
    }

    public struct Rect
    {
        public Rect(float x, float y, float width, float height)
        {
        }
    }

    public static class GUI
    {
        public static void Label(Rect position, string text)
        {
        }

        public static void Box(Rect position, string text)
        {
        }
    }

    public static class Screen
    {
        public static int width => 800;
        public static int height => 600;
    }

    public static class Mathf
    {
        public static float Min(float a, float b) => Math.Min(a, b);
    }

    public static class Debug
    {
        public static void Log(object? message) => Console.WriteLine(message);
        public static void LogException(Exception exception) => Console.Error.WriteLine(exception);
    }
}
