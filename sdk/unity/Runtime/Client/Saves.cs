#nullable enable
using System;
using System.Collections.Generic;
using System.Globalization;
using System.Text;
using System.Threading;
using System.Threading.Tasks;

namespace FluxArena
{
    /// <summary>A save without its content.</summary>
    public class SaveInfo
    {
        public string Slot { get; }

        /// <summary>Goes up by one with every write, and never starts again, also after a deletion.</summary>
        public long Version { get; }
        public long Size { get; }
        public DateTimeOffset? UpdatedAt { get; }

        internal SaveInfo(JsonValue v)
        {
            Slot = v.Str("slot");
            Version = v.Long("version");
            Size = v.Long("size");
            UpdatedAt = Api.Time(v["updatedAt"]);
        }
    }

    public sealed class Save : SaveInfo
    {
        public byte[] Data { get; }

        /// <summary>The content as text.</summary>
        public string Text => Encoding.UTF8.GetString(Data);

        internal Save(JsonValue v) : base(v) => Data = Convert.FromBase64String(v.Str("blob"));
    }

    /// <summary>Which save a write or a deletion replaces.</summary>
    public readonly struct Replaces
    {
        internal readonly bool Any;
        internal readonly long Expected;

        private Replaces(bool any, long expected)
        {
            Any = any;
            Expected = expected;
        }

        /// <summary>The one of the version you read; 0 for a write to a slot that holds none.</summary>
        public static Replaces Version(long version) => new Replaces(false, version);

        /// <summary>Whatever is there, another device's progress included.</summary>
        public static Replaces Whatever => new Replaces(true, 0);
    }

    /// <summary>
    /// A player's saves (docs/web-sdk.md, Saves): named slots of bytes the platform keeps for the player. A write says which version
    /// it replaces, so a second device never overwrites the first unseen: it gets version_conflict, reads, and the game decides what
    /// to keep.
    /// </summary>
    public sealed class Saves
    {
        private readonly PlayerConfig cfg;

        public Saves(PlayerConfig cfg) => this.cfg = cfg;

        /// <summary>The player's saves by slot, without their content.</summary>
        public async Task<IReadOnlyList<SaveInfo>> List(CancellationToken ct = default) =>
            Api.List((await Call("GET", "", null, ct).ConfigureAwait(false))["saves"], s => new SaveInfo(s));

        /// <summary>The save in a slot, or null when it holds none.</summary>
        public async Task<Save?> Get(string slot, CancellationToken ct = default)
        {
            try
            {
                return new Save((await Call("GET", At(slot), null, ct).ConfigureAwait(false))["save"]);
            }
            catch (ArenaException e) when (e.Status == 404)
            {
                return null;
            }
        }

        /// <summary>
        /// Writes a slot and answers the save's new version. Throws ArenaException version_conflict when the save is not the one named
        /// (Get it, and decide which progress to keep), or a limit's code, such as saves_max_bytes.
        /// </summary>
        public async Task<SaveInfo> Put(string slot, byte[] data, Replaces replaces, CancellationToken ct = default)
        {
            var body = JsonValue.Object(("blob", Convert.ToBase64String(data)));
            if (replaces.Any) body["overwrite"] = true;
            else body["expectedVersion"] = replaces.Expected;
            return new SaveInfo((await Call("PUT", At(slot), body, ct).ConfigureAwait(false))["save"]);
        }

        public Task<SaveInfo> Put(string slot, string text, Replaces replaces, CancellationToken ct = default) =>
            Put(slot, Encoding.UTF8.GetBytes(text), replaces, ct);

        /// <summary>Deletes a save. Throws ArenaException version_conflict, or not_found when the slot holds none.</summary>
        public Task Delete(string slot, Replaces replaces, CancellationToken ct = default) =>
            Call("DELETE", At(slot) + (replaces.Any ? "?overwrite=true" : "?expectedVersion=" + replaces.Expected.ToString(CultureInfo.InvariantCulture)), null, ct);

        private static string At(string slot) => "/" + Api.Escape(slot);

        private Task<JsonValue> Call(string method, string rest, object? body, CancellationToken ct) =>
            Api.Call(cfg, method, $"/v1/players/{Api.Escape(cfg.PlayerId)}/saves{rest}", body, ct);
    }
}
