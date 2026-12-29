// Plays one race of coins with the package's sample script: `Play <address of arena.json>`. It prints the winner and the player.
using System.Reflection;
using FluxArena.Tests;
using UnityEngine;

await MainThread.Run(async _ =>
{
    PlayerPrefs.StubReset();
    var sample = new CoinsSample { gameJson = args[0] };
    typeof(CoinsSample).GetMethod("Start", BindingFlags.NonPublic | BindingFlags.Instance)!.Invoke(sample, null);
    var end = DateTime.UtcNow.AddMinutes(2);
    while (sample.Winner == "" && DateTime.UtcNow < end) await Task.Delay(50);
    sample.StubDestroy();
    Console.WriteLine($"{{\"player\":\"{sample.PlayerId}\",\"winner\":\"{sample.Winner}\",\"status\":\"{sample.Status}\"}}");
});
