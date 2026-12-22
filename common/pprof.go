package common

import (
	"fmt"
	"os"
	"runtime/pprof"
	"time"

	"github.com/shirou/gopsutil/cpu"
)

// Monitor 定时监控cpu使用率，超过阈值输出pprof文件
func Monitor() {
	for {
		percent, err := cpu.Percent(time.Second, false)
		if err != nil {
			SysLog(LogText("failed to read cpu usage: %s", err.Error()))
			time.Sleep(30 * time.Second)
			continue
		}
		if len(percent) == 0 {
			time.Sleep(30 * time.Second)
			continue
		}
		if percent[0] > 80 {
			fmt.Println(LogText("cpu usage too high"))
			// write pprof file
			if _, err := os.Stat("./pprof"); os.IsNotExist(err) {
				err := os.Mkdir("./pprof", 0750)
				if err != nil {
					SysLog(LogText("failed to create the pprof directory: %s", err.Error()))
					continue
				}
			}
			f, err := os.OpenFile("./pprof/"+fmt.Sprintf("cpu-%s.pprof", time.Now().Format("20060102150405")), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
			if err != nil {
				SysLog(LogText("failed to create the pprof file: %s", err.Error()))
				continue
			}
			err = pprof.StartCPUProfile(f)
			if err != nil {
				_ = f.Close()
				SysLog(LogText("failed to start pprof: %s", err.Error()))
				continue
			}
			time.Sleep(10 * time.Second) // profile for 10 seconds
			pprof.StopCPUProfile()
			_ = f.Close()
		}
		time.Sleep(30 * time.Second)
	}
}
