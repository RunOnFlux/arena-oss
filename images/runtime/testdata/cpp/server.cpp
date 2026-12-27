// The C++ sample of TestNativeCalls (arena plan P2.8 container lending T12): what a small game server in C++ does with the
// standard library, on the image's libstdc++. It prints one JSON object once it has tried each.
#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstdlib>
#include <filesystem>
#include <fstream>
#include <future>
#include <iostream>
#include <locale>
#include <random>
#include <regex>
#include <shared_mutex>
#include <sstream>
#include <stdexcept>
#include <string>
#include <thread>
#include <vector>

#include <arpa/inet.h>
#include <sys/socket.h>

namespace fs = std::filesystem;

int main() {
  std::atomic<int> threads{0};
  {
    std::vector<std::jthread> all;
    for (int i = 0; i < 8; i++) all.emplace_back([&] { threads++; });
  }
  std::shared_mutex rooms;
  auto sum = std::async(std::launch::async, [&] {
    std::shared_lock lock(rooms);
    return 40 + 2;
  }).get();

  bool caught = false;
  try {
    throw std::runtime_error("thrown");
  } catch (const std::exception &) {
    caught = true;
  }

  fs::path home = std::getenv("ARENA_DATA_DIR") ? std::getenv("ARENA_DATA_DIR") : ".";
  fs::create_directories(home / "saves" / "one");
  std::ofstream(home / "saves" / "one" / "slot.txt") << "saved";
  int files = 0;
  for (const auto &e : fs::recursive_directory_iterator(home / "saves")) files += e.is_regular_file();
  fs::create_directories(fs::temp_directory_path() / "arena-sample"); // TMPDIR

  std::locale::global(std::locale("C.UTF-8"));
  bool matched = std::regex_match(std::string("lobby-42"), std::regex("[a-z]+-[0-9]+"));
  bool drawn = std::random_device{}() != std::random_device{}(); // from the kernel

  std::vector<int> ports;
  std::stringstream list(std::getenv("ARENA_PORTS") ? std::getenv("ARENA_PORTS") : "7001");
  for (std::string p; std::getline(list, p, ',');) {
    int fd = socket(AF_INET, SOCK_DGRAM, 0);
    sockaddr_in at{};
    at.sin_family = AF_INET;
    at.sin_port = htons(static_cast<unsigned short>(std::stoi(p)));
    if (fd >= 0 && bind(fd, reinterpret_cast<sockaddr *>(&at), sizeof at) == 0) ports.push_back(fd);
  }

  // A fixed tick, as a game server runs.
  auto next = std::chrono::steady_clock::now();
  int ticks = 0;
  for (; ticks < 60; ticks++) std::this_thread::sleep_until(next += std::chrono::milliseconds(16));

  std::cout << "{\"threads\":" << threads << ",\"async\":" << sum << ",\"caught\":" << caught << ",\"files\":" << files
            << ",\"matched\":" << matched << ",\"drawn\":" << drawn << ",\"ports\":" << ports.size() << ",\"ticks\":" << ticks
            << "}" << std::endl;
  for (;;) std::this_thread::sleep_for(std::chrono::hours(1));
}
